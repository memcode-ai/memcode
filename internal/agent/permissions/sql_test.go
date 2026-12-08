package permissions

import "testing"

func TestClassifySQLTable(t *testing.T) {
	cases := []struct {
		cmd  string
		risk Risk
		cat  bool
	}{
		// file databases: reads Safe, writes Medium, destruction Dangerous
		{`sqlite3 state.db 'select kind, count(*) from events group by kind'`, Safe, false},
		{`sqlite3 -readonly state.db "select * from t where a='drop table x'"`, Safe, false},
		{`sqlite3 state.db .tables`, Safe, false},
		{`sqlite3 state.db '.schema events'`, Safe, false},
		{`sqlite3 state.db 'pragma table_info(events)'`, Safe, false},
		{`sqlite3 state.db 'explain query plan select 1'`, Safe, false},
		{`sqlite3 state.db 'pragma journal_mode=delete'`, Medium, false},
		{`sqlite3 state.db "insert into t values(1)"`, Medium, false},
		{`sqlite3 state.db "update t set x=1 where id=2"`, Medium, false},
		{`sqlite3 state.db "update t set x=1"`, Dangerous, false},
		{`sqlite3 state.db "delete from t"`, Dangerous, false},
		{`sqlite3 state.db "drop table t"`, Dangerous, false},
		{`sqlite3 state.db '.load ./evil'`, Dangerous, false},
		{`sqlite3 state.db '.shell rm -rf ~'`, Dangerous, false},
		{`sqlite3 state.db`, Medium, false}, // interactive
		{`duckdb x.duckdb 'select 1'`, Safe, false},
		// servers: explicit local vs not
		{`psql -h localhost -c "insert into t values(1)"`, Medium, false},
		{`psql -h localhost -c "drop table t"`, Dangerous, false},
		{`psql -h db.prod.example -c "drop table t"`, Dangerous, true},
		{`psql postgres://u@db.prod.example/app -c "delete from t"`, Dangerous, true},
		{`psql postgres://u@127.0.0.1/app -c "delete from t where id=1"`, Medium, false},
		{`mysql -h 10.0.0.5 -e "insert into t values(1)"`, Dangerous, false},
		{`mysql -e "select 1"`, Safe, false},
		{`psql -c "select 1; drop table x"`, Dangerous, true},
		// non-SQL clients keep the verb scan
		{`mongosh --eval "db.users.drop()"`, Dangerous, true},
	}
	for _, c := range cases {
		r, cat := ClassifyBash(c.cmd)
		if r != c.risk || cat != c.cat {
			t.Errorf("%s = (%v, %v), want (%v, %v)", c.cmd, r, cat, c.risk, c.cat)
		}
	}
}

func TestReadonlySQLite(t *testing.T) {
	if got, ok := ReadonlySQLite(`sqlite3 ~/.memcode/x/state.db 'select 1'`); !ok || got != `sqlite3 -readonly ~/.memcode/x/state.db 'select 1'` {
		t.Fatalf("got %q %v", got, ok)
	}
	for _, c := range []string{
		`sqlite3 -readonly db 'select 1'`,
		`sqlite3 db 'insert into t values(1)'`,
		`sqlite3 db 'select 1' | head`,
		`sqlite3 db 'select 1' > out.txt`,
		`cd x && sqlite3 db 'select 1'`,
	} {
		if got, ok := ReadonlySQLite(c); ok {
			t.Errorf("%q must not be rewritten, got %q", c, got)
		}
	}
}

// An interpreter's arguments belong to its program: `list` doesn't make it a read.
func TestInterpreterHeadsAreNotReads(t *testing.T) {
	for _, c := range []string{"python3 x.py list", "node cli.js show", "python3 -m pip list", "ruby tool.rb info"} {
		if r, _ := ClassifyBash(c); r == Safe {
			t.Errorf("%q classified Safe", c)
		}
	}
	if r, _ := ClassifyBash("python3 --version"); r != Safe {
		t.Error("a version query is a read")
	}
}
