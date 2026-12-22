// Package mask replaces personal data while rows are copied. Every method is
// an SQL expression that runs inside the source database, so the real values
// never leave it. The same value always gives the same result for one key:
// a second sync finds no differences, and equal values stay equal.
package mask

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/yomralioglumert/pgtool/internal/catalog"
	"github.com/yomralioglumert/pgtool/internal/pg"
)

// Keep leaves a column as it is. It is used to make an exception.
const Keep = "keep"

const fixed = "fixed:"

// Methods is the help text for the rules.
const Methods = `  email        user_1f3a...@example.com
  phone        +999 and 11 digits (not a real country code)
  name, first_name, last_name
  hash         32 hex digits, for any text or uuid
  last4        ****1234
  year         January 1 of the same year, for dates
  null         NULL
  fixed:TEXT   always TEXT
  keep         not masked, for an exception to an earlier rule`

// Rule says how the columns that match Pattern are masked.
type Rule struct {
	Pattern string // [schema.]table.column with * and ?, or "auto"
	Method  string
}

func (r Rule) String() string {
	if r.Pattern == "auto" {
		return "auto"
	}
	return r.Pattern + "=" + r.Method
}

// Parse reads rules such as "users.email=email". Empty lines and lines that
// start with # are skipped.
func Parse(lines []string) ([]Rule, error) {
	var out []Rule
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || l[0] == '#' {
			continue
		}
		if l == "auto" {
			out = append(out, Rule{Pattern: l})
			continue
		}
		p, m, ok := strings.Cut(l, "=")
		p, m = strings.TrimSpace(p), strings.TrimSpace(m)
		if n := strings.Count(p, "."); !ok || n < 1 || n > 2 {
			return nil, fmt.Errorf("mask rule %q: write it as table.column=method", l)
		}
		if _, err := path.Match(p, ""); err != nil {
			return nil, fmt.Errorf("mask rule %q: %w", l, err)
		}
		switch m {
		case "email", "phone", "name", "first_name", "last_name", "hash", "last4", "year", "null", Keep:
		default:
			if !strings.HasPrefix(m, fixed) {
				return nil, fmt.Errorf("mask rule %q: unknown method %q, use one of:\n%s", l, m, Methods)
			}
		}
		out = append(out, Rule{p, m})
	}
	return out, nil
}

func (r Rule) match(table, column string) bool {
	key := table + "." + column
	if strings.Count(r.Pattern, ".") == 1 {
		key = key[strings.IndexByte(key, '.')+1:]
	}
	// Match part by part: a * must not run over a dot.
	ps, ks := strings.Split(r.Pattern, "."), strings.SplitN(key, ".", strings.Count(r.Pattern, ".")+1)
	if len(ps) != len(ks) {
		return false
	}
	for i := range ps {
		if ok, _ := path.Match(ps[i], ks[i]); !ok {
			return false
		}
	}
	return true
}

// Set holds the method of every matched column: table key, then column.
type Set map[string]map[string]string

// Resolve finds the method of each column. A later rule wins over an earlier
// one. A rule that matches nothing is an error, because a typo would
// otherwise copy real data. Only tables accepted by use are checked and kept.
func Resolve(cat *catalog.Catalog, rules []Rule, use func(table string) bool) (Set, error) {
	set := Set{}
	put := func(t, c, m string) {
		if set[t] == nil {
			set[t] = map[string]string{}
		}
		set[t][c] = m
	}
	for _, r := range rules {
		if r.Pattern == "auto" {
			for _, f := range Detect(cat) {
				put(f.Table, f.Column, f.Method)
			}
			continue
		}
		found := false
		for k, t := range cat.Tables {
			for _, c := range t.Columns {
				if r.match(k, c.Name) {
					found = true
					put(k, c.Name, r.Method)
				}
			}
		}
		if !found {
			return nil, fmt.Errorf("mask rule %q matches no column in the source", r)
		}
	}
	for k, cols := range set {
		if !use(k) {
			delete(set, k)
			continue
		}
		t := cat.Tables[k]
		for name, m := range cols {
			if m == Keep {
				continue
			}
			if err := check(t, t.Column(name), m); err != nil {
				return nil, fmt.Errorf("mask %s.%s=%s: %w", k, name, m, err)
			}
		}
	}
	return set, nil
}

func check(t *catalog.Table, c *catalog.Column, m string) error {
	for _, pk := range t.PK {
		if pk == c.Name {
			return fmt.Errorf("the column is part of the primary key, which finds the matching rows. Exclude the table, or use %s=%s", c.Name, Keep)
		}
	}
	if m == "null" && c.NotNull {
		return fmt.Errorf("the column is NOT NULL")
	}
	ok := true
	switch base, _, _ := strings.Cut(c.Type, "("); base {
	case "json", "jsonb", "boolean", "bytea", "inet", "cidr", "smallint", "integer", "real", "double precision", "interval", "time", "time without time zone", "time with time zone":
		ok = false
	case "bigint", "numeric":
		ok = m == "phone"
	case "uuid":
		ok = m == "hash"
	case "date", "timestamp without time zone", "timestamp with time zone", "timestamp":
		ok = m == "year"
	default:
		ok = m != "year" && !strings.HasSuffix(c.Type, "[]")
	}
	if !ok && m != "null" && !strings.HasPrefix(m, fixed) {
		return fmt.Errorf("the method does not work for type %s, use null or fixed:VALUE", c.Type)
	}
	return nil
}

// CheckForeignKeys refuses to mask only one side of a foreign key, or the two
// sides differently: the rows would no longer refer to each other.
func (s Set) CheckForeignKeys(fks []ForeignKey) error {
	method := func(t, c string) string {
		if m := s[t][c]; m != "" {
			return m
		}
		return Keep
	}
	for _, f := range fks {
		if a, b := method(f.Table, f.Column), method(f.RefTable, f.RefColumn); a != b {
			return fmt.Errorf("%s.%s (%s) refers to %s.%s (%s): mask both the same way", f.Table, f.Column, a, f.RefTable, f.RefColumn, b)
		}
	}
	return nil
}

// ForeignKey is one column pair of a foreign key. Tables are schema.name.
type ForeignKey struct{ Table, Column, RefTable, RefColumn string }

// ForeignKeysSQL returns the fields of ForeignKey.
const ForeignKeysSQL = `SELECT n.nspname||'.'||c.relname, a.attname, rn.nspname||'.'||rc.relname, ra.attname
	FROM pg_catalog.pg_constraint k
	CROSS JOIN LATERAL unnest(k.conkey, k.confkey) u(col, ref)
	JOIN pg_catalog.pg_class c ON c.oid = k.conrelid JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
	JOIN pg_catalog.pg_class rc ON rc.oid = k.confrelid JOIN pg_catalog.pg_namespace rn ON rn.oid = rc.relnamespace
	JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum = u.col
	JOIN pg_catalog.pg_attribute ra ON ra.attrelid = rc.oid AND ra.attnum = u.ref
	WHERE k.contype = 'f'
	ORDER BY 1, 2, 3, 4`

// Any reports whether a column of the table is masked.
func (s Set) Any(table string) bool {
	for _, m := range s[table] {
		if m != Keep {
			return true
		}
	}
	return false
}

// Expr returns the SQL that replaces a column, or "" when it is not masked.
// col is the quoted column. The caller puts the secret key in place of param,
// a query parameter such as "$1", which Expr uses only when keyed is true.
func Expr(method, typ, col, param string) (sql string, keyed bool) {
	text := col + "::text"
	hash := fmt.Sprintf("encode(sha256(convert_to(%s::text || %s, 'UTF8')), 'hex')", param, text)
	num := fmt.Sprintf("('x' || left(%s, 12))::bit(48)::bigint", hash)
	pick := func(names string, div int) string {
		return fmt.Sprintf("('{%s}'::text[])[1 + (%s / %d) %% %d]", names, num, div, strings.Count(names, ",")+1)
	}
	switch method {
	case "", Keep:
		return "", false
	case "email":
		sql, keyed = "'user_' || left("+hash+", 16) || '@example.com'", true
	case "phone":
		sql, keyed = "'+999' || lpad(("+num+" % 100000000000)::text, 11, '0')", true
	case "first_name":
		sql, keyed = pick(firstNames, 1), true
	case "last_name":
		sql, keyed = pick(lastNames, 1000), true
	case "name":
		sql, keyed = pick(firstNames, 1)+" || ' ' || "+pick(lastNames, 1000), true
	case "hash":
		sql, keyed = "left("+hash+", 32)", true
	case "last4":
		// Short values are hidden completely.
		sql = fmt.Sprintf("CASE WHEN length(%[1]s) < 8 THEN repeat('*', length(%[1]s)) ELSE repeat('*', length(%[1]s) - 4) || right(%[1]s, 4) END", text)
	case "year":
		sql = "date_trunc('year', " + col + "::timestamp)"
	case "null":
		sql = "NULL"
	default:
		sql = fmt.Sprintf("CASE WHEN %s IS NOT NULL THEN %s END", col, pg.QuoteLiteral(strings.TrimPrefix(method, fixed)))
	}
	return "(" + sql + ")::" + typ, keyed
}

// The lists are ASCII so that they fit every database encoding.
const (
	firstNames = "Ada,Alan,Alice,Anna,Aylin,Ben,Boris,Carla,Cem,Clara,Daniel,Defne,Deniz,Elif,Emma,Emre,Eva,Felix,Grace,Hugo,Ida,Iris,Jonas,Julia,Kemal,Lara,Leo,Lina,Maya,Nil,Mila,Nina,Noah,Olga,Omar,Paul,Rosa,Selin,Tom,Zoe"
	lastNames  = "Acar,Adams,Aksoy,Baker,Bauer,Berg,Brown,Clark,Costa,Demir,Duran,Evans,Fischer,Garcia,Hill,Holm,Jansen,Kaya,Keller,King,Koch,Lang,Lee,Lopez,Martin,Meyer,Moore,Novak,Polat,Price,Rossi,Sahin,Silva,Smith,Stone,Tekin,Turner,Weber,Wood,Young"
)

// Finding is a column whose name looks like personal data.
type Finding struct {
	Table, Column, Method string
	PK                    bool // cannot be masked
}

func (f Finding) Rule() Rule { return Rule{f.Table + "." + f.Column, f.Method} }

// Detect guesses by column name and type, in table order.
func Detect(cat *catalog.Catalog) []Finding {
	var out []Finding
	for k, t := range cat.Tables {
		pk := map[string]bool{}
		for _, c := range t.PK {
			pk[c] = true
		}
		for _, c := range t.Columns {
			if m := guess(t.Name, c); m != "" && c.Generated == "" {
				out = append(out, Finding{k, c.Name, m, pk[c.Name]})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Table+"."+out[i].Column < out[j].Table+"."+out[j].Column
	})
	return out
}

// words turns "homePhone" and "home_phone" into "_home_phone_".
func words(s string) string {
	var b strings.Builder
	b.WriteByte('_')
	lower := false
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			if lower {
				b.WriteByte('_')
			}
			b.WriteRune(r + 'a' - 'A')
			lower = false
		case r == ' ' || r == '-':
			b.WriteByte('_')
			lower = false
		default:
			b.WriteRune(r)
			lower = true
		}
	}
	b.WriteByte('_')
	return b.String()
}

var textRules = []struct{ method, names string }{
	{"email", "email e_mail mail eposta e_posta"},
	{"phone", "phone phone_number telephone mobile gsm telefon tel cep fax whatsapp"},
	{"hash", "password passwd pwd sifre parola secret token api_key apikey pin otp"},
	{"hash", "tckn tc_no tc_kimlik kimlik_no ssn national_id identity_number passport passport_no passport_number tax_id tax_no tax_number vergi_no vkn"},
	{"last4", "iban card_number card_no cardnumber kart_no account_number hesap_no"},
	{"first_name", "first_name firstname given_name middle_name"},
	{"last_name", "last_name lastname surname family_name soyad soyadi soyisim"},
	{"name", "full_name fullname ad_soyad adsoyad isim_soyisim contact_name customer_name recipient_name holder_name"},
	{"hash", "address address1 address2 street adres postcode postal_code zip_code"},
	{fixed + "0.0.0.0", "ip ip_address ip_addr remote_addr"},
}

func guess(table string, c *catalog.Column) string {
	w := words(c.Name)
	has := func(names string) bool {
		for _, n := range strings.Fields(names) {
			if strings.Contains(w, "_"+n+"_") {
				return true
			}
		}
		return false
	}
	base, _, _ := strings.Cut(c.Type, "(")
	switch {
	case base == "date" || strings.HasPrefix(base, "timestamp"):
		if has("birth birthday birth_date birthdate date_of_birth dob dogum dogum_tarihi") {
			return "year"
		}
	case base == "inet":
		return fixed + "0.0.0.0"
	case base == "text" || base == "character varying" || base == "character" || base == "citext" || strings.HasSuffix(base, ".citext"):
		for _, r := range textRules {
			if has(r.names) {
				return r.method
			}
		}
		// A bare "name" is personal only in a table about people.
		if w == "_name_" || w == "_ad_" || w == "_isim_" {
			for _, p := range strings.Fields("user customer member person people employee contact patient student client musteri kullanici personel hasta ogrenci uye") {
				if tw := words(table); strings.Contains(tw, "_"+p+"_") || strings.Contains(tw, "_"+p+"s_") {
					return "name"
				}
			}
		}
	}
	return ""
}
