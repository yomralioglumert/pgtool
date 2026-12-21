package backup

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yomralioglumert/pgtool/internal/config"
)

// s3Storage is a small client for the few S3 calls backups need. It works with
// AWS, Cloudflare R2, MinIO and other compatible services, and keeps the AWS
// SDK out of the binary.
type s3Storage struct {
	base           string // scheme://host[/bucket], no trailing slash
	region, prefix string
	access, secret string
	client         *http.Client
}

const (
	minPart  = 16 << 20
	maxParts = 10000
	s3Tries  = 4
)

func newS3(s config.Storage) (*s3Storage, error) {
	fields := []*string{&s.Endpoint, &s.Region, &s.Bucket, &s.Prefix, &s.AccessKey, &s.SecretKey}
	for _, f := range fields {
		v, err := config.Expand(*f)
		if err != nil {
			return nil, err
		}
		*f = strings.TrimSpace(v)
	}
	c := &s3Storage{region: s.Region, access: s.AccessKey, secret: s.SecretKey}
	if p := strings.Trim(s.Prefix, "/"); p != "" {
		c.prefix = p + "/"
	}
	if s.Endpoint == "" {
		if c.region == "" {
			c.region = "us-east-1"
		}
		c.base = "https://s3." + c.region + ".amazonaws.com/" + awsEscape(s.Bucket, true)
	} else {
		if c.region == "" {
			c.region = "auto" // what R2 expects; MinIO accepts any region by default
		}
		ep := s.Endpoint
		if !strings.Contains(ep, "://") {
			ep = "https://" + ep
		}
		u, err := url.Parse(ep)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return nil, fmt.Errorf("invalid S3 endpoint %q", s.Endpoint)
		}
		c.base = strings.TrimRight(ep, "/") + "/" + awsEscape(s.Bucket, true)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 5 * time.Minute
	c.client = &http.Client{Transport: tr}
	return c, nil
}

func (c *s3Storage) Put(ctx context.Context, key string, r io.Reader, sizeHint int64) error {
	// R2 wants all parts but the last to have the same size, so pick one that
	// fits the 10000 part limit up front, with room for a wrong hint.
	part := max(int64(minPart), sizeHint/(maxParts/2))
	buf := make([]byte, part)
	n, err := io.ReadFull(r, buf)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		_, err := c.do(ctx, "PUT", key, nil, buf[:n])
		return err
	}
	if err != nil {
		return err
	}

	res, err := c.do(ctx, "POST", key, url.Values{"uploads": {""}}, nil)
	if err != nil {
		return err
	}
	var init struct{ UploadId string }
	if err := xml.Unmarshal(res.body, &init); err != nil || init.UploadId == "" {
		return fmt.Errorf("s3: unexpected answer to multipart start: %.200s", res.body)
	}
	id := url.Values{"uploadId": {init.UploadId}}
	err = c.putParts(ctx, key, init.UploadId, buf, n, r)
	if err != nil {
		// Unfinished parts are billed until aborted, so clean up even when
		// ctx is already cancelled.
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if _, aerr := c.do(actx, "DELETE", key, id, nil); aerr != nil {
			err = fmt.Errorf("%w (and the unfinished upload could not be removed: %v)", err, aerr)
		}
	}
	return err
}

func (c *s3Storage) putParts(ctx context.Context, key, id string, buf []byte, n int, r io.Reader) error {
	type part struct {
		PartNumber int
		ETag       string
	}
	var done struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Part    []part
	}
	for last := false; ; {
		num := len(done.Part) + 1
		if num > maxParts {
			return errors.New("s3: backup is too large for the part size")
		}
		res, err := c.do(ctx, "PUT", key, url.Values{"partNumber": {strconv.Itoa(num)}, "uploadId": {id}}, buf[:n])
		if err != nil {
			return err
		}
		done.Part = append(done.Part, part{num, res.header.Get("ETag")})
		if last {
			break
		}
		n, err = io.ReadFull(r, buf)
		if err == io.EOF {
			break
		}
		if last = err == io.ErrUnexpectedEOF; err != nil && !last {
			return err
		}
	}
	body, err := xml.Marshal(done)
	if err != nil {
		return err
	}
	res, err := c.do(ctx, "POST", key, url.Values{"uploadId": {id}}, body)
	if err != nil {
		return err
	}
	// This call can answer 200 and still carry an error.
	if bytes.Contains(res.body, []byte("<Error>")) {
		return s3Error(200, res.body)
	}
	return nil
}

func (c *s3Storage) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	resp, err := c.send(ctx, "GET", c.prefix+key, nil, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, s3Error(resp.StatusCode, b)
	}
	return resp.Body, nil
}

func (c *s3Storage) List(ctx context.Context, prefix string) ([]object, error) {
	var out []object
	q := url.Values{"list-type": {"2"}, "prefix": {c.prefix + prefix}}
	for {
		res, err := c.doKey(ctx, "GET", "", q, nil)
		if err != nil {
			return nil, err
		}
		var page struct {
			Contents []struct {
				Key  string
				Size int64
			}
			IsTruncated           bool
			NextContinuationToken string
		}
		if err := xml.Unmarshal(res.body, &page); err != nil {
			return nil, fmt.Errorf("s3: read listing: %w", err)
		}
		for _, o := range page.Contents {
			out = append(out, object{strings.TrimPrefix(o.Key, c.prefix), o.Size})
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			return out, nil
		}
		q.Set("continuation-token", page.NextContinuationToken)
	}
}

func (c *s3Storage) Delete(ctx context.Context, key string) error {
	_, err := c.do(ctx, "DELETE", key, nil, nil)
	return err
}

type s3Result struct {
	header http.Header
	body   []byte
}

func (c *s3Storage) do(ctx context.Context, method, key string, q url.Values, body []byte) (*s3Result, error) {
	return c.doKey(ctx, method, c.prefix+key, q, body)
}

// doKey sends one request and retries network errors, 429 and 5xx.
func (c *s3Storage) doKey(ctx context.Context, method, key string, q url.Values, body []byte) (*s3Result, error) {
	var last error
	for try := range s3Tries {
		if try > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second << (try - 1)):
			}
		}
		res, retry, err := c.once(ctx, method, key, q, body)
		if err == nil {
			return res, nil
		}
		if last = err; !retry || ctx.Err() != nil {
			break
		}
	}
	return nil, last
}

func (c *s3Storage) once(ctx context.Context, method, key string, q url.Values, body []byte) (*s3Result, bool, error) {
	// A dead connection must not hang a scheduled backup forever.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	resp, err := c.send(ctx, method, key, q, body)
	if err != nil {
		return nil, true, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, true, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, resp.StatusCode == 429 || resp.StatusCode >= 500, s3Error(resp.StatusCode, b)
	}
	return &s3Result{resp.Header, b}, false, nil
}

func (c *s3Storage) send(ctx context.Context, method, key string, q url.Values, body []byte) (*http.Response, error) {
	u := c.base
	if key != "" {
		u += "/" + awsEscape(key, false)
	}
	if len(q) > 0 {
		u += "?" + canonicalQuery(q)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c.sign(req, body, time.Now().UTC())
	return c.client.Do(req)
}

// sign adds an AWS Signature Version 4 header.
func (c *s3Storage) sign(req *http.Request, body []byte, now time.Time) {
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	stamp := now.Format("20060102T150405Z")
	day := stamp[:8]
	req.Header.Set("x-amz-date", stamp)
	req.Header.Set("x-amz-content-sha256", hash)

	names := []string{"host"}
	vals := map[string]string{"host": req.URL.Host}
	for k, v := range req.Header {
		k = strings.ToLower(k)
		names = append(names, k)
		vals[k] = strings.TrimSpace(v[0])
	}
	sort.Strings(names)
	var hdr strings.Builder
	for _, k := range names {
		hdr.WriteString(k + ":" + vals[k] + "\n")
	}
	signed := strings.Join(names, ";")
	canonical := strings.Join([]string{req.Method, req.URL.EscapedPath(), req.URL.RawQuery, hdr.String(), signed, hash}, "\n")
	csum := sha256.Sum256([]byte(canonical))
	scope := day + "/" + c.region + "/s3/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + hex.EncodeToString(csum[:])
	k := []byte("AWS4" + c.secret)
	for _, s := range []string{day, c.region, "s3", "aws4_request", toSign} {
		h := hmac.New(sha256.New, k)
		h.Write([]byte(s))
		k = h.Sum(nil)
	}
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s,SignedHeaders=%s,Signature=%s",
		c.access, scope, signed, hex.EncodeToString(k)))
}

// awsEscape percent-encodes everything but unreserved characters, as SigV4
// requires; url.PathEscape leaves more characters alone.
func awsEscape(s string, slash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' ||
			strings.IndexByte("-_.~", ch) >= 0 || ch == '/' && !slash {
			b.WriteByte(ch)
		} else {
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		keys[i] = awsEscape(k, true) + "=" + awsEscape(q.Get(k), true)
	}
	return strings.Join(keys, "&")
}

func s3Error(status int, body []byte) error {
	var e struct{ Code, Message string }
	if xml.Unmarshal(body, &e) == nil && e.Code != "" {
		return fmt.Errorf("s3: %s: %s (HTTP %d)", e.Code, e.Message, status)
	}
	return fmt.Errorf("s3: HTTP %d", status)
}
