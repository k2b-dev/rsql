package sqlite

import (
	"strings"

	"github.com/k2b-dev/rsql/internal/domain"
)

// FTS5's hidden table-name column accepts maintenance commands, including
// disabling secure-delete. SQLite's authorizer sees only the INSERT target,
// not its columns. Reject that column explicitly in direct SQL and stored
// trigger definitions; ordinary document inserts remain available. rsql owns
// FTS configuration. Literal values are never interpreted as SQL keywords.
func rejectFTSControlInserts(query string, tables map[string]bool) error {
	if len(tables) == 0 {
		return nil
	}
	tokens := ftsSQLTokens(query)
	keyword := func(i int, value string) bool {
		return i < len(tokens) && tokens[i].keyword && tokens[i].text == value
	}
	for i := range tokens {
		insert, replace := keyword(i, "insert"), keyword(i, "replace")
		if !insert && !replace {
			continue
		}
		j := i + 1
		if insert && keyword(j, "or") {
			j += 2 // The conflict action is one keyword; SQLite validates it.
		}
		if keyword(j, "into") {
			j++
		} else if insert {
			continue
		}
		if j+2 < len(tokens) && tokens[j+1].symbol(".") {
			j += 2
		}
		if j >= len(tokens) || !tables[tokens[j].text] {
			continue
		}
		table := tokens[j].text
		j++
		if keyword(j, "as") {
			j += 2
		}
		if j >= len(tokens) || !tokens[j].symbol("(") {
			continue // Hidden columns are excluded from implicit column lists.
		}
		commandColumn, column := -1, 0
		for j++; j < len(tokens) && !tokens[j].symbol(")"); j++ {
			if tokens[j].text == table {
				if commandColumn >= 0 {
					return domain.NewError(domain.ErrSQLForbidden, 400, "duplicate FTS5 command columns are not allowed")
				}
				commandColumn = column
			}
			if tokens[j].symbol(",") {
				column++
			}
		}
		if commandColumn >= 0 && !ftsLiteralDelete(tokens, j+1, commandColumn) {
			return domain.NewError(domain.ErrSQLForbidden, 400, "FTS5 maintenance commands are managed by rsql; literal delete commands are allowed")
		}
	}
	return nil
}

type ftsSQLToken struct {
	text    string
	keyword bool
	literal bool
	punct   bool
}

func (t ftsSQLToken) symbol(s string) bool { return t.punct && t.text == s }

// External-content indexes need INSERT ... VALUES('delete', rowid, old text).
// Accept a single literal delete command; computed commands and multi-row
// command inserts cannot bypass the configuration boundary.
func ftsLiteralDelete(tokens []ftsSQLToken, i, commandColumn int) bool {
	if i+1 >= len(tokens) || !tokens[i].keyword || tokens[i].text != "values" || !tokens[i+1].symbol("(") {
		return false
	}
	i += 2
	depth, column, valid := 1, 0, false
	for ; i < len(tokens); i++ {
		token := tokens[i]
		if depth == 1 && column == commandColumn && !valid {
			if !token.literal || token.text != "delete" || i+1 == len(tokens) || (!tokens[i+1].symbol(",") && !tokens[i+1].symbol(")")) {
				return false
			}
			valid = true
		}
		if token.symbol("(") {
			depth++
		} else if token.symbol(")") {
			depth--
			if depth == 0 {
				if !valid || i+1 == len(tokens) {
					return valid
				}
				next := tokens[i+1]
				return next.symbol(";") || next.keyword && (next.text == "end" || next.text == "returning")
			}
		} else if token.symbol(",") && depth == 1 {
			column++
		}
	}
	return false
}

// Statement framing already rejects comments and unterminated statement
// boundaries. Tokenize SQLite's four quoting forms, including doubled quotes.
func ftsSQLTokens(query string) []ftsSQLToken {
	var tokens []ftsSQLToken
	for i := 0; i < len(query); {
		if strings.HasPrefix(query[i:], "\ufeff") {
			i += len("\ufeff")
			continue
		}
		c := query[i]
		if c == ' ' || c >= '\t' && c <= '\r' {
			i++
			continue
		}
		if c == '\'' || c == '"' || c == '`' || c == '[' {
			end := c
			if c == '[' {
				end = ']'
			}
			i++
			var value strings.Builder
			for i < len(query) {
				if query[i] == end {
					i++
					if end == ']' || i == len(query) || query[i] != end {
						break
					}
				}
				value.WriteByte(query[i])
				i++
			}
			tokens = append(tokens, ftsSQLToken{text: strings.ToLower(value.String()), literal: c == '\''})
			continue
		}
		start := i
		i++
		if wordStart(c) {
			for i < len(query) && wordByte(query[i]) && !strings.HasPrefix(query[i:], "\ufeff") {
				i++
			}
		}
		tokens = append(tokens, ftsSQLToken{text: strings.ToLower(query[start:i]), keyword: wordStart(c), punct: !wordStart(c)})
	}
	return tokens
}
