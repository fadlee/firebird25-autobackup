// Package fbcred resolves the Firebird credentials used by gbak, in the same
// order as the former backup.sh. It never runs a shell.
package fbcred

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Credentials for gbak. Source describes where the password came from and is
// safe to show; Password is not.
type Credentials struct {
	User     string
	Password string
	Role     string
	Source   string
}

// Resolve applies env overrides over the SYSDBA.password file.
func Resolve(envUser, envPassword, role, passwordFile string) (Credentials, error) {
	c := Credentials{User: envUser, Password: envPassword, Role: role, Source: "BACKUP_PASSWORD environment variable"}
	if c.Role == "" {
		c.Role = "RDB$ADMIN"
	}
	if c.User != "" && c.Password != "" {
		return c, nil
	}
	vars := map[string]string{}
	f, err := os.Open(passwordFile)
	switch {
	case err == nil:
		defer f.Close()
		if vars, err = Parse(f); err != nil {
			return c, fmt.Errorf("read %s: %w", passwordFile, err)
		}
	case c.Password == "" && errors.Is(err, os.ErrNotExist):
		return c, fmt.Errorf("%s not found: the server may not have finished initialising (or set BACKUP_PASSWORD)", passwordFile)
	case c.Password == "":
		return c, err
	}
	if c.User == "" {
		c.User = vars["ISC_USER"]
	}
	if c.User == "" {
		c.User = "SYSDBA"
	}
	if c.Password == "" {
		c.Source = passwordFile
		c.Password = vars["ISC_PASSWD"]
		if c.Password == "" {
			c.Password = vars["ISC_PASSWORD"]
		}
	}
	if c.Password == "" {
		return c, fmt.Errorf("no password for user %s: set BACKUP_PASSWORD or check %s", c.User, passwordFile)
	}
	return c, nil
}

// Parse reads KEY=value assignments as written by the upstream entrypoint
// (plain) and by the wrapper (printf %q: backslash escapes and $'...').
func Parse(r io.Reader) (map[string]string, error) {
	vars := map[string]string{}
	s := bufio.NewScanner(r)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, raw, ok := strings.Cut(line, "=")
		if !ok || strings.ContainsAny(key, " \t") {
			continue
		}
		vars[key] = unquote(raw)
	}
	return vars, s.Err()
}

// unquote interprets one shell word without expansions. Unquoted blanks are
// kept (the upstream file does not quote), except before a trailing comment.
func unquote(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == '\\':
			if i+1 < len(s) {
				b.WriteByte(s[i+1])
			}
			i += 2
		case c == '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				b.WriteString(s[i:])
				return b.String()
			}
			b.WriteString(s[i+1 : i+1+end])
			i += end + 2
		case c == '"':
			i++
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\"\\$`", s[i+1]) >= 0 {
					i++
				}
				b.WriteByte(s[i])
				i++
			}
			i++
		case c == '$' && i+1 < len(s) && s[i+1] == '\'':
			i += 2 + ansiC(&b, s[i+2:])
		case (c == ' ' || c == '\t') && strings.HasPrefix(strings.TrimLeft(s[i:], " \t"), "#"):
			return b.String()
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// ansiC decodes the body of $'...' and returns the bytes consumed, including
// the closing quote.
func ansiC(b *strings.Builder, s string) int {
	simple := map[byte]byte{'a': 7, 'b': 8, 'e': 27, 'E': 27, 'f': 12, 'n': 10, 'r': 13, 't': 9, 'v': 11, '\\': '\\', '\'': '\'', '"': '"', '?': '?'}
	i := 0
	for i < len(s) {
		if s[i] == '\'' {
			return i + 1
		}
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			i++
			continue
		}
		e := s[i+1]
		i += 2
		if v, ok := simple[e]; ok {
			b.WriteByte(v)
			continue
		}
		digits := func(max, base int) (int64, int) {
			n := 0
			for n < max && i+n < len(s) {
				if _, err := strconv.ParseUint(s[i+n:i+n+1], base, 8); err != nil {
					break
				}
				n++
			}
			v, _ := strconv.ParseInt(s[i:i+n], base, 64)
			return v, n
		}
		switch {
		case e >= '0' && e <= '7':
			i--
			v, n := digits(3, 8)
			b.WriteByte(byte(v))
			i += n
		case e == 'x':
			v, n := digits(2, 16)
			b.WriteByte(byte(v))
			i += n
		case e == 'u' || e == 'U':
			width := 4
			if e == 'U' {
				width = 8
			}
			v, n := digits(width, 16)
			b.Write(utf8.AppendRune(nil, rune(v)))
			i += n
		default:
			b.WriteByte('\\')
			b.WriteByte(e)
		}
	}
	return i
}
