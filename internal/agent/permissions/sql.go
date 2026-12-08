package permissions

import (
	"net/url"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// sql.go — what a SQL client will do, read from the SQL it is handed: -c/-e/
// --command/--query values, and for file databases (sqlite3, duckdb) the
// positional SQL after the database path. Each statement is scanned with its
// string literals removed, so a quoted 'drop table x' is data, not a verb.
// Comments are NOT removed: MySQL runs /*! … */ and `--x` isn't a comment
// there, so stripping them could hide live SQL; leaving them in can only
// raise.
//
//	reads (select, explain, show, pragma x, .tables, .schema, …)   Safe
//	writes                                                          Medium
//	drop, truncate, delete/update without where, .load, .shell      Dangerous
//
// A database server not explicitly local (no -h, or a remote host/URI — psql
// also reads PGHOST, which the command doesn't show) is someone's real data:
// its writes are Dangerous and its destructive statements catastrophic. This
// is a keyword scan, not a parser; anything unrecognized stays Medium.

// fileDBClients run against a local database file.
var fileDBClients = set("sqlite3", "duckdb")

// sqlDialectClients are the clients sql.go understands; the rest of
// sqlClients (mongo, redis-cli) keep the verb-token scan.
var sqlDialectClients = set("sqlite3", "duckdb", "psql", "pgcli", "mysql", "mariadb", "mycli", "cockroach", "clickhouse-client")

// sqlValueFlags take a separate value (so the value isn't read as the db or SQL).
var sqlValueFlags = set("-cmd", "-separator", "-nullvalue", "-newline", "-init", "-h", "--host", "-p", "--port",
	"-U", "--username", "-u", "--user", "-d", "--dbname", "--database", "-D", "-f", "--file", "-o", "--output",
	"-P", "--pset", "-v", "--set", "--variable", "-S", "--socket")

func classifySQL(argv []string) (Risk, bool) {
	head := baseHead(argv[0])
	if !sqlDialectClients[head] {
		return classifyQueryVerbs(argv)
	}
	var sql []string
	for _, flag := range []string{"--command", "--eval", "-c", "-e", "--execute", "--query", "-cmd"} {
		if v, ok := flagValue(argv, flag); ok && v != "" {
			sql = append(sql, v)
		}
	}
	if fileDBClients[head] {
		// sqlite3 [opts] FILE [SQL...]: everything after the database file is SQL.
		seenDB := false
		args := argv[1:]
		for i := 0; i < len(args); i++ {
			a := args[i]
			if strings.HasPrefix(a, "-") {
				if sqlValueFlags[a] {
					i++
				}
				continue
			}
			if !seenDB {
				seenDB = true
				continue
			}
			sql = append(sql, a)
		}
	}
	if len(sql) == 0 {
		return Medium, false // interactive session or a script on stdin — can't see it
	}
	risk := Safe
	for _, stmt := range sqlStatements(strings.Join(sql, ";\n")) {
		if r := sqlStatementRisk(stmt); r > risk {
			risk = r
		}
	}
	if !fileDBClients[head] && !sqlLocalServer(argv) {
		switch risk {
		case Dangerous:
			return Dangerous, true
		case Medium:
			// A write to a server that may be someone's real data.
			if sqlHasWrite(sql) {
				return Dangerous, false
			}
		}
	}
	return risk, false
}

// sqlHasWrite reports a write verb anywhere in the (string-stripped) SQL.
func sqlHasWrite(sql []string) bool {
	for _, stmt := range sqlStatements(strings.Join(sql, ";\n")) {
		for _, tok := range sqlTokens(stmt) {
			if sqlWriteVerbs[tok] {
				return true
			}
		}
	}
	return false
}

// sqlStatements splits SQL on ; and newlines-before-dot-commands, with string
// literals ('…', "…") replaced by a placeholder. A backslash is NOT treated as
// an escape: where it is one, the literal ends later than we think and more
// text is scanned (the safe direction).
func sqlStatements(sql string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if t := strings.TrimSpace(cur.String()); t != "" {
			out = append(out, t)
		}
		cur.Reset()
	}
	lineStart := true
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		switch {
		case c == '\'' || c == '"':
			j := strings.IndexByte(sql[i+1:], c)
			if j < 0 {
				cur.WriteString(sql[i:]) // unterminated: keep it visible
				i = len(sql)
				continue
			}
			cur.WriteString(" _str_ ")
			i += j + 1
			lineStart = false
			continue
		case c == ';':
			flush()
			lineStart = true
			continue
		case c == '\n':
			cur.WriteByte(c)
			lineStart = true
			continue
		case c == '.' && lineStart && strings.TrimSpace(cur.String()) == "":
			// sqlite dot-command: one per line
			end := strings.IndexByte(sql[i:], '\n')
			if end < 0 {
				end = len(sql) - i
			}
			flush()
			out = append(out, strings.TrimSpace(sql[i:i+end]))
			i += end
			continue
		case c != ' ' && c != '\t' && c != '\r':
			lineStart = false
		}
		cur.WriteByte(c)
	}
	flush()
	return out
}

var (
	sqlDotSafe   = set(".tables", ".schema", ".indexes", ".indices", ".headers", ".mode", ".dump", ".fullschema", ".dbinfo", ".show", ".width", ".timer", ".databases", ".stats", ".help", ".quit", ".exit", ".nullvalue", ".separator", ".print", ".eqp", ".expert", ".lint")
	sqlDotDanger = set(".load", ".shell", ".system", ".restore", ".recover", ".clone", ".save", ".backup", ".import")
)

// sqlStatementRisk classifies one statement.
func sqlStatementRisk(stmt string) Risk {
	if strings.HasPrefix(stmt, ".") {
		f := strings.Fields(strings.ToLower(stmt))
		switch {
		case sqlDotSafe[f[0]]:
			return Safe
		case sqlDotDanger[f[0]]:
			return Dangerous
		}
		return Medium // .read / .output / .once / unknown
	}
	toks := sqlTokens(stmt)
	if len(toks) == 0 {
		return Safe
	}
	if toks[0] == "pragma" {
		if strings.Contains(stmt, "=") {
			return Medium // a pragma assignment changes the database
		}
		return Safe
	}
	hasWhere := false
	for _, t := range toks {
		if t == "where" {
			hasWhere = true
		}
	}
	risk := Safe
	for i, t := range toks {
		switch {
		case t == "drop" || t == "truncate":
			return Dangerous
		case (t == "delete" || t == "update") && !hasWhere:
			return Dangerous
		case t == "pragma":
			if strings.Contains(stmt, "=") || (i+2 < len(toks) && toks[i+1] == "writable_schema") {
				risk = Medium // a pragma assignment changes the database
			}
		case sqlWriteVerbs[t] || t == "attach" || t == "detach" || t == "load_extension":
			risk = Medium
		}
	}
	if risk == Safe && !sqlReadVerbs[toks[0]] {
		return Medium // not positively a read
	}
	return risk
}

// sqlLocalServer reports a server client pointed explicitly at this machine:
// -h/--host localhost/127.0.0.1/::1 or a socket path, or a URI with such a host.
func sqlLocalServer(argv []string) bool {
	local := func(h string) bool {
		h = strings.Trim(strings.ToLower(h), "[]")
		return h == "localhost" || h == "127.0.0.1" || h == "::1" || strings.HasPrefix(h, "/")
	}
	for _, f := range []string{"-h", "--host"} {
		if v, ok := flagValue(argv, f); ok {
			return local(v)
		}
	}
	for _, a := range argv[1:] {
		if strings.Contains(a, "://") {
			if u, err := url.Parse(a); err == nil {
				return local(u.Hostname())
			}
		}
		if strings.HasPrefix(a, "host=") {
			return local(strings.TrimPrefix(a, "host="))
		}
	}
	return false
}

// ReadonlySQLite returns command with -readonly added when it is a single
// sqlite3 invocation classified Safe that doesn't already open read-only —
// so even a misread query can't write the database.
func ReadonlySQLite(command string) (string, bool) {
	f, err := parse(command)
	if err != nil || len(f.Stmts) != 1 || len(f.Stmts[0].Redirs) > 0 {
		return command, false
	}
	call, ok := f.Stmts[0].Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 || baseHead(wordText(call.Args[0])) != "sqlite3" {
		return command, false
	}
	argv := wordsToArgv(call.Args)
	for _, a := range argv[1:] {
		if a == "-readonly" || a == "--readonly" {
			return command, false
		}
	}
	if r, cat := classifyArgv(argv, 0); r != Safe || cat {
		return command, false
	}
	if r, _ := ClassifyBash(command); r != Safe {
		return command, false
	}
	end := int(call.Args[0].End().Offset())
	if end <= 0 || end > len(command) {
		return command, false
	}
	return command[:end] + " -readonly" + command[end:], true
}
