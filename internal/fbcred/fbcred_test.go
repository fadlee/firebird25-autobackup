package fbcred

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The %q forms below are what bash's `printf %q` emits.
func TestParse(t *testing.T) {
	cases := []struct{ raw, want string }{
		{`masterkey`, `masterkey`},
		{`p@ss/w+rd=1`, `p@ss/w+rd=1`},
		{`a\ b\$c`, `a b$c`},
		{`p@ss\ word\$1`, `p@ss word$1`},
		{`it\'s\"q\\`, `it's"q\`},
		{`$'line\nbreak'`, "line\nbreak"},
		{`$'tab\there\'q'`, "tab\there'q"},
		{`$'\303\251'`, "é"},
		{`$'\x41'`, "A"},
		{`''`, ``},
		{`'a $b'`, `a $b`},
		{`"a \"b\" \$c"`, `a "b" $c`},
		{`value # comment`, `value`},
		{`with#hash`, `with#hash`},
	}
	for _, c := range cases {
		m, err := Parse(strings.NewReader("ISC_PASSWD=" + c.raw + "\n"))
		if err != nil {
			t.Fatal(err)
		}
		if m["ISC_PASSWD"] != c.want {
			t.Errorf("%q: got %q want %q", c.raw, m["ISC_PASSWD"], c.want)
		}
	}
}

func TestParseUpstreamFile(t *testing.T) {
	m, err := Parse(strings.NewReader(`# Firebird generated password for user SYSDBA is:

ISC_USER=SYSDBA
ISC_PASSWD=abc123
# Your password can be changed to a more suitable one using the
# /usr/local/firebird/bin/gsec utility.

# Set for interop with 3.0
export ISC_PASSWORD=abc123
`))
	if err != nil || m["ISC_USER"] != "SYSDBA" || m["ISC_PASSWD"] != "abc123" || m["ISC_PASSWORD"] != "abc123" {
		t.Fatalf("%v %v", m, err)
	}
}

func TestResolve(t *testing.T) {
	file := filepath.Join(t.TempDir(), "SYSDBA.password")
	os.WriteFile(file, []byte("ISC_USER=SYSDBA\nISC_PASSWD=fromfile\n"), 0o600)

	c, err := Resolve("", "", "", file)
	if err != nil || c.User != "SYSDBA" || c.Password != "fromfile" || c.Role != "RDB$ADMIN" || c.Source != file {
		t.Fatalf("%+v %v", c, err)
	}
	c, err = Resolve("backup", "envpw", "MYROLE", file)
	if err != nil || c.User != "backup" || c.Password != "envpw" || c.Role != "MYROLE" {
		t.Fatalf("%+v %v", c, err)
	}
	// User override alone still takes the password from the file.
	if c, _ = Resolve("backup", "", "", file); c.User != "backup" || c.Password != "fromfile" {
		t.Fatalf("%+v", c)
	}
	if _, err = Resolve("", "", "", file+".missing"); err == nil {
		t.Fatal("missing file and no env password must fail")
	}
	if c, err = Resolve("", "envpw", "", file+".missing"); err != nil || c.User != "SYSDBA" {
		t.Fatalf("%+v %v", c, err)
	}
}
