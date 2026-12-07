package dbpolicy

import (
	"errors"
	"sort"
	"strings"
	"unicode"
)

// SQL tokens retain quoted identifiers but discard strings and comments. Table
// candidates inside subqueries are scanned too; identifiers are never read from literals.
func sqlTokens(q string) ([]string, error) {
	return tokenizeSQL(q, false)
}

func tokenizeSQL(q string, keepQuotes bool) ([]string, error) {
	var out []string
	for i := 0; i < len(q); {
		c := q[i]
		if unicode.IsSpace(rune(c)) {
			i++
			continue
		}
		if c == '#' || (c == '-' && i+2 < len(q) && q[i:i+2] == "--" && q[i+2] <= ' ') {
			for i < len(q) && q[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < len(q) && q[i+1] == '*' {
			if keepQuotes && i+2 < len(q) && q[i+2] == '!' {
				return nil, errors.New("executable comment has uncertain write targets")
			}
			end := strings.Index(q[i+2:], "*/")
			if end < 0 {
				return nil, errors.New("unclosed comment")
			}
			i += end + 4
			continue
		}
		if c == '\'' || c == '"' || c == '`' {
			quote := c
			i++
			var token strings.Builder
			closed := false
			for i < len(q) {
				if q[i] == '\\' && quote != '`' {
					i += 2
					continue
				}
				if q[i] == quote {
					if i+1 < len(q) && q[i+1] == quote {
						token.WriteByte(quote)
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				token.WriteByte(q[i])
				i++
			}
			if !closed {
				return nil, errors.New("unclosed quote")
			}
			if quote == '`' {
				name := strings.ToLower(token.String())
				if keepQuotes {
					name = "`" + name + "`"
				}
				out = append(out, name)
			} else {
				out = append(out, "?")
			}
			continue
		}
		if c == '_' || unicode.IsLetter(rune(c)) {
			j := i + 1
			for j < len(q) && (q[j] == '_' || q[j] == '$' || unicode.IsLetter(rune(q[j])) || unicode.IsDigit(rune(q[j]))) {
				j++
			}
			out = append(out, strings.ToLower(q[i:j]))
			i = j
			continue
		}
		out = append(out, string(c))
		i++
	}
	return out, nil
}

// ParseTables extracts the physical tables referenced by supported MySQL statements.
// Control statements and constant SELECTs intentionally have an empty table set.
func parseTableTokens(tok []string) ([]string, error) {
	if len(tok) == 0 {
		return nil, errors.New("empty statement")
	}
	switch tok[0] {
	case "select", "insert", "replace", "update", "delete", "alter", "create", "drop", "truncate", "rename", "with", "explain", "show", "set", "use", "do", "analyze", "optimize", "check", "kill", "start", "begin", "commit", "rollback", "savepoint", "release":
	default:
		return nil, errors.New("unsupported statement")
	}
	using := -1
	if tok[0] == "delete" {
		using = deleteUsingClause(tok)
	}
	ctes := make(map[string]bool)
	if tok[0] == "with" {
		for i := 1; i+2 < len(tok); i++ {
			if tok[i+1] == "as" && tok[i+2] == "(" {
				ctes[tok[i]] = true
			}
		}
	}
	found := make(map[string]bool)
	add := func(i int) {
		for i < len(tok) && (tok[i] == "if" || tok[i] == "not" || tok[i] == "exists" || tok[i] == "only" || tok[i] == "low_priority" || tok[i] == "ignore") {
			i++
		}
		if i >= len(tok) || tok[i] == "(" || tok[i] == "?" {
			return
		}
		// JSON_TABLE is a row-producing function, not a physical table. Keep
		// scanning its arguments so nested physical subqueries remain checked.
		rowSource := i > 0 && (tok[i-1] == "from" || tok[i-1] == "join" || tok[i-1] == "straight_join" || tok[i-1] == ",")
		if rowSource && tok[i] == "json_table" && i+1 < len(tok) && tok[i+1] == "(" {
			return
		}
		name := tok[i]
		if name == "select" || name == "set" || name == "values" || name == "dual" {
			return
		}
		if i+2 < len(tok) && tok[i+1] == "." {
			name = tok[i] + "." + tok[i+2]
		}
		if !ctes[name] {
			found[name] = true
		}
	}
	depth := 0
	fromDepth := make(map[int]bool)
	for i, t := range tok {
		if t == "(" {
			depth++
		}
		if t == ")" {
			delete(fromDepth, depth)
			depth--
		}
		switch t {
		case "where", "group", "order", "having", "limit", "union", "set", "values":
			delete(fromDepth, depth)
		case ",":
			if fromDepth[depth] {
				add(i + 1)
			}
		}
		switch t {
		case "using":
			// Only DELETE's table-reference clause introduces tables. In
			// CONVERT(expr USING charset), USING names a character set.
			if tok[0] == "delete" && depth == 0 {
				fromDepth[depth] = true
				add(i + 1)
			}
		case "into":
			// SELECT ... INTO @var assigns session variables, not a table.
			if (tok[0] == "select" || tok[0] == "with") && i+1 < len(tok) && tok[i+1] == "@" {
				continue
			}
			add(i + 1)
		case "from", "join", "straight_join":
			if t == "from" && depth == 0 && using > i {
				continue
			}
			if t == "from" {
				fromDepth[depth] = true
			}
			add(i + 1)
		case "update":
			if i == 0 || (i > 0 && tok[i-1] == ")") {
				fromDepth[depth] = true
				add(i + 1)
			}
		case "to":
			if tok[0] == "rename" {
				add(i + 1)
			}
		case "table":
			if i > 1 && tok[i-1] == "temporary" && tok[i-2] == "create" {
				add(i + 1)
			}
			if i > 0 {
				switch tok[i-1] {
				case "alter", "create", "drop", "truncate", "rename", "analyze", "optimize", "check":
					add(i + 1)
				}
			}
		case "on":
			if len(tok) > 2 && (tok[0] == "create" || tok[0] == "drop") && (tok[1] == "index" || tok[1] == "unique") {
				add(i + 1)
			}
		}
	}
	out := make([]string, 0, len(found))
	for name := range found {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

func mutatingTokens(tokens []string) bool {
	if len(tokens) == 0 {
		return false
	}
	switch tokens[0] {
	case "insert", "replace", "update", "delete", "alter", "create", "drop", "truncate", "rename", "kill", "start", "begin", "commit", "rollback", "savepoint", "release":
		return true
	}
	for i := range tokens {
		if lockingClause(tokens, i) {
			return true
		}
	}
	return false
}

func lockingClause(tok []string, i int) bool {
	if i+1 < len(tok) && tok[i] == "for" && (tok[i+1] == "update" || tok[i+1] == "share") {
		return true
	}
	return i+3 < len(tok) && tok[i] == "lock" && tok[i+1] == "in" && tok[i+2] == "share" && tok[i+3] == "mode"
}

// topToken ignores nested expressions and quoted identifiers. An uncertain
// target parse always leaves the policy using its complete reference set.
func topToken(tok []string, word string, start int) int {
	depth := 0
	for i, t := range tok {
		if i >= start && depth == 0 && t == word && (i == 0 || tok[i-1] != ".") {
			return i
		}
		switch t {
		case "(":
			depth++
		case ")":
			depth--
		}
	}
	return -1
}

func closeParen(tok []string, start int) int {
	depth := 0
	for i := start; i < len(tok); i++ {
		switch tok[i] {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func sqlName(token string) (string, bool) {
	if strings.HasPrefix(token, "`") && strings.HasSuffix(token, "`") && len(token) > 2 {
		return token[1 : len(token)-1], true
	}
	for i, r := range token {
		if r != '_' && !unicode.IsLetter(r) && (i == 0 || !unicode.IsDigit(r)) {
			return "", false
		}
	}
	switch token {
	case "", "select", "with", "set", "from", "where", "join", "straight_join", "on", "using", "as", "left", "right", "inner", "outer", "cross", "natural", "for", "lock", "group", "order", "having", "limit", "union":
		return "", false
	}
	return token, true
}

func tableName(tok []string, start int) (string, int, bool) {
	if start >= len(tok) {
		return "", start, false
	}
	name, ok := sqlName(tok[start])
	if !ok {
		return "", start, false
	}
	start++
	if start+1 < len(tok) && tok[start] == "." && tok[start+1] != "*" {
		part, valid := sqlName(tok[start+1])
		if !valid {
			return "", start, false
		}
		name += "." + part
		start += 2
	}
	return name, start, true
}

func joinModifier(t string) bool {
	switch t {
	case "left", "right", "inner", "outer", "cross", "natural":
		return true
	}
	return false
}

// tableReferences returns only outer physical factors. Derived SELECTs are
// accepted only where they cannot themselves be update targets. Alias collisions
// and parenthesized join groups fall back rather than guessing their roles.
func tableReferences(tok []string, derivedOK bool) ([]string, map[string]string, bool) {
	var names []string
	aliases := make(map[string]string)
	bind := func(alias, name string) bool {
		prior, exists := aliases[alias]
		if exists && prior != name {
			return false
		}
		aliases[alias] = name
		return true
	}
	for i := 0; i < len(tok); {
		var name string
		derived := tok[i] == "("
		if derived {
			if !derivedOK || i+1 >= len(tok) || (tok[i+1] != "select" && tok[i+1] != "with") {
				return nil, nil, false
			}
			end := closeParen(tok, i)
			if end < 0 {
				return nil, nil, false
			}
			i = end + 1
		} else {
			var ok bool
			name, i, ok = tableName(tok, i)
			if !ok {
				return nil, nil, false
			}
			names = append(names, name)
			base := name[strings.LastIndex(name, ".")+1:]
			if !bind(name, name) || !bind(base, name) {
				return nil, nil, false
			}
		}
		alias := ""
		if i < len(tok) && tok[i] == "as" {
			i++
			if i >= len(tok) {
				return nil, nil, false
			}
			var ok bool
			alias, ok = sqlName(tok[i])
			if !ok {
				return nil, nil, false
			}
			i++
		} else if i < len(tok) {
			if candidate, ok := sqlName(tok[i]); ok {
				alias = candidate
				i++
			}
		}
		if derived && alias == "" || alias != "" && !bind(alias, name) {
			return nil, nil, false
		}
		if i < len(tok) && (tok[i] == "on" || tok[i] == "using") {
			i++
			for i < len(tok) {
				if tok[i] == "(" {
					end := closeParen(tok, i)
					if end < 0 {
						return nil, nil, false
					}
					i = end + 1
					continue
				}
				if (i == 0 || tok[i-1] != ".") && (tok[i] == "," || tok[i] == "join" || tok[i] == "straight_join" || joinModifier(tok[i])) {
					break
				}
				i++
			}
		}
		if i == len(tok) {
			return names, aliases, true
		}
		if tok[i] == "," {
			i++
		} else {
			for i < len(tok) && joinModifier(tok[i]) {
				i++
			}
			if i >= len(tok) || (tok[i] != "join" && tok[i] != "straight_join") {
				return nil, nil, false
			}
			i++
		}
		if i == len(tok) {
			return nil, nil, false
		}
	}
	return nil, nil, false
}

func referenceEnd(tok []string, start int) int {
	end := len(tok)
	for _, word := range []string{"where", "group", "having", "order", "limit", "for", "lock", "into", "union"} {
		if i := topToken(tok, word, start); i >= 0 && i < end {
			end = i
		}
	}
	return end
}

func deleteTargets(tok []string, aliases map[string]string) ([]string, bool) {
	var names []string
	for i := 0; i < len(tok); {
		alias, next, ok := tableName(tok, i)
		if !ok {
			return nil, false
		}
		i = next
		if i+1 < len(tok) && tok[i] == "." && tok[i+1] == "*" {
			i += 2
		}
		name, exists := aliases[alias]
		if !exists || name == "" {
			return nil, false
		}
		names = append(names, name)
		if i == len(tok) {
			return names, true
		}
		if tok[i] != "," {
			return nil, false
		}
		i++
	}
	return nil, false
}

// DELETE FROM a,b USING refs is distinct from a JOIN ... USING(columns).
func deleteUsingClause(tok []string) int {
	start := 1
	for start < len(tok) && (tok[start] == "low_priority" || tok[start] == "quick" || tok[start] == "ignore") {
		start++
	}
	if start >= len(tok) || tok[start] != "from" {
		return -1
	}
	using := topToken(tok, "using", start+1)
	if using < 0 {
		return -1
	}
	for i := start + 1; i < using; {
		_, next, ok := tableName(tok[:using], i)
		if !ok {
			return -1
		}
		if next+1 < using && tok[next] == "." && tok[next+1] == "*" {
			next += 2
		}
		if next == using {
			return using
		}
		if tok[next] != "," {
			return -1
		}
		i = next + 1
	}
	return -1
}

func parseDeleteTargets(tok []string, start int) ([]string, bool) {
	from := topToken(tok, "from", start)
	if from < 0 {
		return nil, false
	}
	if from == start {
		if using := deleteUsingClause(tok); using >= 0 {
			_, aliases, ok := tableReferences(tok[using+1:referenceEnd(tok, using+1)], true)
			if !ok {
				return nil, false
			}
			return deleteTargets(tok[from+1:using], aliases)
		}
		names, _, ok := tableReferences(tok[from+1:referenceEnd(tok, from+1)], false)
		return names, ok && len(names) == 1
	}
	_, aliases, ok := tableReferences(tok[from+1:referenceEnd(tok, from+1)], true)
	if !ok {
		return nil, false
	}
	return deleteTargets(tok[start:from], aliases)
}

func parseDDLTargets(tok []string) ([]string, bool) {
	start := 1
	for start < len(tok) && (tok[start] == "temporary" || tok[start] == "unique" || tok[start] == "fulltext" || tok[start] == "spatial") {
		start++
	}
	if start >= len(tok) {
		return nil, false
	}
	if tok[start] == "index" && (tok[0] == "create" || tok[0] == "drop") {
		on := topToken(tok, "on", start+1)
		if on < 0 {
			return nil, false
		}
		name, _, ok := tableName(tok, on+1)
		return []string{name}, ok
	}
	if tok[start] == "table" {
		start++
	} else if tok[0] != "truncate" {
		return nil, false
	}
	for start < len(tok) && (tok[start] == "if" || tok[start] == "not" || tok[start] == "exists") {
		start++
	}
	name, next, ok := tableName(tok, start)
	if !ok {
		return nil, false
	}
	names := []string{name}
	switch tok[0] {
	case "create":
		return names, true
	case "alter":
		for i := topToken(tok, "rename", next); i >= 0; i = topToken(tok, "rename", i+1) {
			j := i + 1
			if j < len(tok) && (tok[j] == "column" || tok[j] == "index" || tok[j] == "key") {
				continue
			}
			if j < len(tok) && (tok[j] == "to" || tok[j] == "as") {
				j++
			}
			to, _, valid := tableName(tok, j)
			if !valid {
				return nil, false
			}
			names = append(names, to)
		}
		return names, true
	case "truncate":
		return names, next == len(tok)
	case "drop":
		for next < len(tok) {
			if (tok[next] == "restrict" || tok[next] == "cascade") && next+1 == len(tok) {
				return names, true
			}
			if tok[next] != "," {
				return nil, false
			}
			name, next, ok = tableName(tok, next+1)
			if !ok {
				return nil, false
			}
			names = append(names, name)
		}
		return names, true
	case "rename":
		for {
			if next >= len(tok) || tok[next] != "to" {
				return nil, false
			}
			name, next, ok = tableName(tok, next+1)
			if !ok {
				return nil, false
			}
			names = append(names, name)
			if next == len(tok) {
				return names, true
			}
			if tok[next] != "," {
				return nil, false
			}
			name, next, ok = tableName(tok, next+1)
			if !ok {
				return nil, false
			}
			names = append(names, name)
		}
	}
	return nil, false
}

// parseWriteTargets is deliberately partial. false means every referenced table
// remains a potential write target. A successful empty set is meaningful for a
// locking SELECT whose FROM consists exclusively of derived subqueries.
func parseWriteTargets(tok []string) ([]string, bool) {
	if len(tok) > 0 && tok[len(tok)-1] == ";" {
		tok = tok[:len(tok)-1]
	}
	if len(tok) == 0 {
		return nil, false
	}
	depth := 0
	for _, t := range tok {
		switch t {
		case "(":
			depth++
		case ")":
			depth--
		case ";":
			return nil, false
		}
		if depth < 0 {
			return nil, false
		}
	}
	if depth != 0 {
		return nil, false
	}
	start := 1
	for start < len(tok) {
		switch tok[start] {
		case "low_priority", "high_priority", "delayed", "ignore", "quick":
			start++
		default:
			goto body
		}
	}
body:
	switch tok[0] {
	case "insert", "replace":
		if start < len(tok) && tok[start] == "into" {
			start++
		}
		name, _, ok := tableName(tok, start)
		return []string{name}, ok
	case "update":
		set := topToken(tok, "set", start)
		if set <= start {
			return nil, false
		}
		names, _, ok := tableReferences(tok[start:set], false)
		return names, ok
	case "delete":
		return parseDeleteTargets(tok, start)
	case "create", "alter", "drop", "truncate", "rename":
		return parseDDLTargets(tok)
	case "select":
		if topToken(tok, "union", 1) >= 0 {
			return nil, false
		}
		locking := false
		depth := 0
		for i, token := range tok {
			if lockingClause(tok, i) {
				// Explicit nested locks are not a read-only subquery. Leave
				// these shapes conservative rather than dropping their locks.
				if depth != 0 {
					return nil, false
				}
				locking = true
			}
			if token == "(" {
				depth++
			}
			if token == ")" {
				depth--
			}
		}
		if !locking {
			return nil, false
		}
		from := topToken(tok, "from", 1)
		if from < 0 {
			return []string{}, true
		}
		names, _, ok := tableReferences(tok[from+1:referenceEnd(tok, from+1)], true)
		return names, ok
	}
	return nil, false
}
