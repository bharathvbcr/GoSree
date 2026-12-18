package gate

import (
	"errors"
	"strings"
	"unicode"
)

// CleanEnv returns a copy of environ with any -toolexec / --toolexec flags
// stripped from GOFLAGS so nested package loading never re-enters the gate.
func CleanEnv(environ []string) []string {
	env := make([]string, 0, len(environ))
	for _, entry := range environ {
		if strings.HasPrefix(entry, "GOFLAGS=") {
			val := strings.TrimPrefix(entry, "GOFLAGS=")
			sanitized := SanitizeGOFLAGS(val)
			if sanitized != "" {
				env = append(env, "GOFLAGS="+sanitized)
			}
			continue
		}
		env = append(env, entry)
	}
	return env
}

// SanitizeGOFLAGS strips -toolexec=... / --toolexec=... and two-token
// -toolexec <val> / --toolexec <val> flags from a GOFLAGS value while
// preserving quoting and all other flags.
func SanitizeGOFLAGS(val string) string {
	tokens, err := splitQuoted(val)
	if err != nil {
		// Fall back to whitespace splitting if quotes are malformed.
		tokens = strings.Fields(val)
	}

	var kept []string
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if tok == "-toolexec" || tok == "--toolexec" {
			// Two-token form: also consume the following argument.
			if i+1 < len(tokens) {
				i++
			}
			continue
		}
		if strings.HasPrefix(tok, "-toolexec=") || strings.HasPrefix(tok, "--toolexec=") {
			continue
		}
		kept = append(kept, tok)
	}

	if len(kept) == 0 {
		return ""
	}
	return joinQuoted(kept)
}

// splitQuoted splits s into whitespace-separated tokens, respecting single- and
// double-quoted substrings using Go's GOFLAGS / internal/quoted rules.
func splitQuoted(s string) ([]string, error) {
	var args []string
	var buf strings.Builder
	inToken := false
	var quote rune

	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				buf.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
			inToken = true
		case unicode.IsSpace(r):
			if inToken {
				args = append(args, buf.String())
				buf.Reset()
				inToken = false
			}
		default:
			buf.WriteRune(r)
			inToken = true
		}
	}

	if quote != 0 {
		return nil, errors.New("unterminated quote in GOFLAGS")
	}
	if inToken {
		args = append(args, buf.String())
	}
	return args, nil
}

// joinQuoted joins tokens into a GOFLAGS-compatible string, quoting any token
// that is empty or contains whitespace or quote characters.
func joinQuoted(tokens []string) string {
	out := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		out = append(out, quoteToken(tok))
	}
	return strings.Join(out, " ")
}

func quoteToken(tok string) string {
	if tok == "" {
		return "''"
	}
	needsQuote := false
	hasSingle := false
	hasDouble := false
	for _, r := range tok {
		if unicode.IsSpace(r) {
			needsQuote = true
		} else if r == '\'' {
			needsQuote = true
			hasSingle = true
		} else if r == '"' {
			needsQuote = true
			hasDouble = true
		}
	}
	if !needsQuote {
		return tok
	}
	if !hasSingle {
		return "'" + tok + "'"
	}
	if !hasDouble {
		return `"` + tok + `"`
	}
	// Contains both single and double quotes: concatenate quoted segments.
	var b strings.Builder
	for _, part := range strings.Split(tok, "'") {
		if b.Len() > 0 {
			b.WriteString(`"'"`)
		}
		if part != "" {
			b.WriteByte('\'')
			b.WriteString(part)
			b.WriteByte('\'')
		}
	}
	return b.String()
}
