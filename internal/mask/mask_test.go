package mask

import (
	"strings"
	"testing"

	"github.com/yomralioglumert/pgtool/internal/catalog"
)

func cat() *catalog.Catalog {
	t := func(name string, pk string, cols ...string) *catalog.Table {
		t := &catalog.Table{Schema: "public", Name: name, PK: []string{pk}}
		for _, c := range cols {
			n, ty, _ := strings.Cut(c, " ")
			t.Columns = append(t.Columns, &catalog.Column{Name: n, Type: ty})
		}
		return t
	}
	return &catalog.Catalog{Tables: map[string]*catalog.Table{
		"public.users": t("users", "id", "id integer", "email character varying(80)", "email_verified boolean", "homePhone text", "name text", "birth_date date", "meta jsonb", "ip inet", "company text", "tags text[]"),
		"public.items": t("items", "id", "id integer", "name text", "description text", "pinned text", "hotel text"),
		"public.mails": t("mails", "email", "email text"),
	}}
}

func all(string) bool { return true }

func TestDetect(t *testing.T) {
	var got []string
	for _, f := range Detect(cat()) {
		s := f.Rule().String()
		if f.PK {
			s += " pk"
		}
		got = append(got, strings.TrimPrefix(s, "public."))
	}
	want := "mails.email=email pk|users.birth_date=year|users.email=email|users.homePhone=phone|users.ip=fixed:0.0.0.0|users.name=name"
	if s := strings.Join(got, "|"); s != want {
		t.Errorf("got  %s\nwant %s", s, want)
	}
}

func TestResolve(t *testing.T) {
	noMails := func(s string) bool { return s != "public.mails" }
	resolve := func(use func(string) bool, lines ...string) (Set, error) {
		r, err := Parse(lines)
		if err != nil {
			return nil, err
		}
		return Resolve(cat(), r, use)
	}
	s, err := resolve(noMails, "# all", "", "auto", "users.name = keep", "*.meta=fixed:{\"a\": \"b=c.d\"}", "public.*.company=hash")
	if err != nil {
		t.Fatal(err)
	}
	u := s["public.users"]
	if u["email"] != "email" || u["name"] != Keep || u["meta"] != `fixed:{"a": "b=c.d"}` || u["company"] != "hash" || !s.Any("public.users") || s.Any("public.items") {
		t.Errorf("%v", s)
	}
	for rule, want := range map[string]string{
		"users.emial=email":     "matches no column",
		"email=email":           "table.column",
		"users.email":           "table.column",
		"users.email=emial":     "unknown method",
		"a.b.c.d=hash":          "table.column",
		"users.[=hash":          "syntax error",
		"users.meta=hash":       "does not work for type jsonb",
		"users.tags=email":      "does not work for type text[]",
		"users.email=year":      "does not work",
		"users.id=null":         "primary key",
		"auto":                  "primary key", // public.mails
		"public.users.*x=email": "matches no column",
	} {
		if _, err := resolve(all, rule); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", rule, err, want)
		}
	}
}

func TestForeignKeys(t *testing.T) {
	fk := []ForeignKey{{"public.a", "mail", "public.b", "mail"}}
	if err := (Set{"public.a": {"mail": "email"}}).CheckForeignKeys(fk); err == nil {
		t.Error("one side: want an error")
	}
	if err := (Set{"public.a": {"mail": "email"}, "public.b": {"mail": "email"}}).CheckForeignKeys(fk); err != nil {
		t.Error(err)
	}
}
