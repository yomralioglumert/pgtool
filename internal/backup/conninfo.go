package backup

import (
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
)

// conninfo holds libpq keywords. pg_dump gets it as a keyword string without
// the password, which would otherwise be visible in the process list.
type conninfo map[string]string

// Pool settings that pgx accepts but libpq rejects.
var pgxOnly = []string{"statement_cache_capacity", "description_cache_capacity",
	"default_query_exec_mode", "min_read_buffer_size"}

func parseConninfo(s string) (conninfo, error) {
	var c conninfo
	var err error
	if strings.HasPrefix(s, "postgres://") || strings.HasPrefix(s, "postgresql://") {
		c, err = parseURI(s)
	} else {
		c, err = parseKeywords(s)
	}
	if err != nil {
		return nil, err
	}
	for k := range c {
		if strings.HasPrefix(k, "pool_") {
			delete(c, k)
		}
	}
	for _, k := range pgxOnly {
		delete(c, k)
	}
	return c, nil
}

func parseURI(s string) (conninfo, error) {
	// Hosts are split by hand: net/url rejects libpq's "h1:1,h2:2" form.
	i := strings.Index(s, "://") + 3
	end := len(s)
	if j := strings.IndexAny(s[i:], "/?"); j >= 0 {
		end = i + j
	}
	auth := s[i:end]
	userinfo, hosts := "", auth
	if j := strings.LastIndexByte(auth, '@'); j >= 0 {
		userinfo, hosts = auth[:j+1], auth[j+1:]
	}
	u, err := url.Parse(s[:i] + userinfo + "h" + s[end:])
	if err != nil {
		// url.Error quotes the input, which holds the password.
		return nil, errors.New("invalid connection URL (special characters in the password must be percent-encoded)")
	}
	c := conninfo{}
	set := func(k, v string) {
		if v != "" {
			c[k] = v
		}
	}
	if u.User != nil {
		pw, _ := u.User.Password()
		set("user", u.User.Username())
		set("password", pw)
	}
	set("dbname", strings.TrimPrefix(u.Path, "/"))
	var hs, ps []string
	hasPort := false
	for _, h := range strings.Split(hosts, ",") {
		port := ""
		if j := strings.LastIndexByte(h, ':'); j > strings.LastIndexByte(h, ']') {
			h, port = h[:j], h[j+1:]
			hasPort = hasPort || port != ""
		}
		h, err := url.PathUnescape(strings.Trim(h, "[]"))
		if err != nil {
			return nil, errors.New("invalid host in connection URL")
		}
		hs, ps = append(hs, h), append(ps, port)
	}
	set("host", strings.Join(hs, ","))
	if hasPort {
		c["port"] = strings.Join(ps, ",")
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, errors.New("invalid parameters in connection URL")
	}
	for k, v := range q {
		c[k] = v[len(v)-1]
	}
	return c, nil
}

func parseKeywords(s string) (conninfo, error) {
	c := conninfo{}
	for s = strings.TrimSpace(s); s != ""; s = strings.TrimSpace(s) {
		i := strings.IndexByte(s, '=')
		if i <= 0 {
			return nil, errors.New("invalid connection string: expected keyword=value pairs or a postgres:// URL")
		}
		k := strings.TrimSpace(s[:i])
		s = strings.TrimLeft(s[i+1:], " \t\r\n")
		quoted := strings.HasPrefix(s, "'")
		if quoted {
			s = s[1:]
		}
		var v strings.Builder
		closed := false
		j := 0
		for ; j < len(s); j++ {
			if s[j] == '\\' && j+1 < len(s) {
				j++
			} else if quoted && s[j] == '\'' {
				closed = true
				j++
				break
			} else if !quoted && strings.IndexByte(" \t\r\n", s[j]) >= 0 {
				break
			}
			v.WriteByte(s[j])
		}
		if quoted && !closed {
			return nil, errors.New("invalid connection string: unterminated quote")
		}
		c[k], s = v.String(), s[j:]
	}
	return c, nil
}

// String renders the keywords; pgx and libpq both read this form.
func (c conninfo) String() string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	esc := strings.NewReplacer(`\`, `\\`, `'`, `\'`)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s='%s' ", k, esc.Replace(c[k]))
	}
	return strings.TrimSpace(b.String())
}

func (c conninfo) with(k, v string) conninfo {
	n := conninfo{k: v}
	for ck, cv := range c {
		if ck != k {
			n[ck] = cv
		}
	}
	return n
}

// forTool splits c into a printable argument and the environment with secrets.
func (c conninfo) forTool() (arg string, env []string) {
	pub := conninfo{}
	for k, v := range c {
		if k == "password" {
			env = append(env, "PGPASSWORD="+v)
			continue
		}
		pub[k] = v
	}
	return pub.String(), env
}
