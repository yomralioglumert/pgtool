package pg

import "testing"

func TestConninfo(t *testing.T) {
	for in, want := range map[string]string{
		"postgres://u:p%40%27x@h:5433/db?sslmode=require&pool_max_conns=5": `dbname='db' host='h' password='p@\'x' port='5433' sslmode='require' user='u'`,
		"postgresql://u@h1:1,h2:2/db":                                      `dbname='db' host='h1,h2' port='1,2' user='u'`,
		"postgres://[::1]:5432/db":                                         `dbname='db' host='::1' port='5432'`,
		"postgres:///db?host=/var/run/postgresql":                          `dbname='db' host='/var/run/postgresql'`,
		`host=h user = u password='a \'b\\' dbname=db`:                     `dbname='db' host='h' password='a \'b\\' user='u'`,
	} {
		c, err := ParseConninfo(in)
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if got := c.String(); got != want {
			t.Errorf("%s\n got %s\nwant %s", in, got, want)
		}
		again, err := ParseConninfo(c.String())
		if err != nil || again.String() != want {
			t.Errorf("round trip of %s: %v %v", want, again, err)
		}
	}
	for _, bad := range []string{"nonsense", "password='open", "postgres://u:%zz@h/db"} {
		if _, err := ParseConninfo(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}
