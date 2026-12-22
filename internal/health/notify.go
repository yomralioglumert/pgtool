package health

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"strings"
	"time"

	"github.com/yomralioglumert/pgtool/internal/config"
)

// Send delivers a message to a channel. Errors never contain its secrets.
func Send(ctx context.Context, ch config.Channel, subject, body string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	secret, err := config.Secret(ch.Secret)
	if err != nil {
		return err
	}
	if ch.Type == "slack" {
		return sendSlack(ctx, secret, subject, body)
	}
	return sendMail(ctx, ch, secret, subject, body)
}

func sendSlack(ctx context.Context, hook, subject, body string) error {
	esc := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	b, _ := json.Marshal(map[string]string{"text": "*" + esc.Replace(subject) + "*\n" + esc.Replace(body)})
	req, err := http.NewRequestWithContext(ctx, "POST", hook, bytes.NewReader(b))
	if err != nil {
		return errors.New("slack: the webhook address is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		// url.Error shows the address, which is the secret.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("slack: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return fmt.Errorf("slack: %s %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

func sendMail(ctx context.Context, ch config.Channel, password, subject, body string) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("e-mail: %w", err)
		}
	}()
	host, port, err := net.SplitHostPort(ch.SMTP)
	if err != nil {
		return err
	}
	from, err := mail.ParseAddress(ch.From)
	if err != nil {
		return err
	}
	to, err := mail.ParseAddressList(ch.To)
	if err != nil {
		return err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", ch.SMTP)
	if err != nil {
		return err
	}
	defer conn.Close()
	if d, ok := ctx.Deadline(); ok {
		conn.SetDeadline(d)
	}
	tc := &tls.Config{ServerName: host}
	if port == "465" {
		conn = tls.Client(conn, tc)
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	if ok, _ := c.Extension("STARTTLS"); ok && port != "465" {
		if err := c.StartTLS(tc); err != nil {
			return err
		}
	}
	if ch.User != "" {
		// PlainAuth refuses to send the password without TLS, except to localhost.
		if err := c.Auth(smtp.PlainAuth("", ch.User, password, host)); err != nil {
			return err
		}
	}
	if err := c.Mail(from.Address); err != nil {
		return err
	}
	var names []string
	for _, a := range to {
		if err := c.Rcpt(a.Address); err != nil {
			return err
		}
		names = append(names, a.String())
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s@pgtool>\r\nMIME-Version: 1.0\r\n"+
		"Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n",
		from, strings.Join(names, ", "), mime.QEncoding.Encode("utf-8", subject), time.Now().Format(time.RFC1123Z), rand.Text())
	enc := base64.StdEncoding.EncodeToString([]byte(strings.ReplaceAll(body, "\n", "\r\n")))
	for len(enc) > 0 {
		n := min(76, len(enc))
		fmt.Fprintf(w, "%s\r\n", enc[:n])
		enc = enc[n:]
	}
	if err := w.Close(); err != nil {
		return err
	}
	c.Quit() // the message is accepted, a failure here does not matter
	return nil
}

// SendTest sends a message that shows the channel works.
func SendTest(ctx context.Context, ch config.Channel) error {
	return Send(ctx, ch, "pgtool: test message", "This channel works. Health checks that use it will write here.")
}
