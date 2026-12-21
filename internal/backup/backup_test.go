package backup

import (
	"net/http"
	"testing"
	"time"

	"github.com/robfig/cron/v3"
)

func TestConninfo(t *testing.T) {
	for in, want := range map[string]string{
		"postgres://u:p%40%27x@h:5433/db?sslmode=require&pool_max_conns=5": `dbname='db' host='h' password='p@\'x' port='5433' sslmode='require' user='u'`,
		"postgresql://u@h1:1,h2:2/db":                                      `dbname='db' host='h1,h2' port='1,2' user='u'`,
		"postgres://[::1]:5432/db":                                         `dbname='db' host='::1' port='5432'`,
		"postgres:///db?host=/var/run/postgresql":                          `dbname='db' host='/var/run/postgresql'`,
		`host=h user = u password='a \'b\\' dbname=db`:                     `dbname='db' host='h' password='a \'b\\' user='u'`,
	} {
		c, err := parseConninfo(in)
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if got := c.String(); got != want {
			t.Errorf("%s\n got %s\nwant %s", in, got, want)
		}
		again, err := parseConninfo(c.String())
		if err != nil || again.String() != want {
			t.Errorf("round trip of %s: %v %v", want, again, err)
		}
	}
	for _, bad := range []string{"nonsense", "password='open", "postgres://u:%zz@h/db"} {
		if _, err := parseConninfo(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestExpired(t *testing.T) {
	now := time.Date(2026, 1, 31, 12, 0, 0, 0, time.UTC)
	var fs []File
	for d := range 10 {
		fs = append(fs, File{Time: now.AddDate(0, 0, -d*5)})
	}
	for _, c := range []struct{ last, days, want int }{
		{0, 0, 0}, {3, 0, 7}, {0, 11, 7}, {5, 11, 5}, {1, 30, 3}, {0, 1, 9}, {50, 1, 0},
	} {
		if got := len(expired(fs, c.last, c.days, now)); got != c.want {
			t.Errorf("last=%d days=%d: got %d want %d", c.last, c.days, got, c.want)
		}
	}
	old := []File{{Time: now.AddDate(-1, 0, 0)}}
	if len(expired(old, 0, 1, now)) != 0 {
		t.Error("the newest backup must stay, however old it is")
	}
}

func TestParseName(t *testing.T) {
	if f, ok := parseName("prod", "prod-20260102T030405Z.dump.age"); !ok || !f.Encrypted || f.Time.Hour() != 3 {
		t.Errorf("got %+v %v", f, ok)
	}
	for _, n := range []string{"prod-eu-20260102T030405Z.dump", "../prod-20260102T030405Z.dump", "prod-20260102T030405Z.dump.tmp", "notes.txt"} {
		if _, ok := parseName("prod", n); ok {
			t.Errorf("%s must be ignored", n)
		}
	}
}

func TestDue(t *testing.T) {
	at := func(d, h int) time.Time { return time.Date(2026, 1, d, h, 0, 0, 0, time.Local) }
	daily, _ := cron.ParseStandard("0 3 * * *")
	never, _ := cron.ParseStandard("0 0 30 2 *")
	for _, c := range []struct {
		name string
		s    schedState
		sch  cron.Schedule
		now  time.Time
		want bool
	}{
		{"before time", schedState{base: at(5, 4)}, daily, at(6, 2), false},
		{"on time", schedState{base: at(5, 4)}, daily, at(6, 3), true},
		{"missed while asleep", schedState{base: at(5, 4)}, daily, at(9, 14), true},
		{"waiting for retry", schedState{base: at(5, 4), retryAt: at(6, 5)}, daily, at(6, 4), false},
		{"impossible date", schedState{base: at(5, 4)}, never, at(6, 4), false},
	} {
		if got := c.s.due(c.sch, c.now); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}

// The example from the AWS "Signature Calculations for the Authorization
// Header" documentation.
func TestSignV4(t *testing.T) {
	c := &s3Storage{region: "us-east-1", access: "AKIAIOSFODNN7EXAMPLE", secret: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}
	req, _ := http.NewRequest("GET", "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	c.sign(req, nil, time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=host;range;x-amz-content-sha256;x-amz-date,Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
