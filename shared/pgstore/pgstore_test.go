package pgstore

import "testing"

func TestRebindPreservesLiterals(t *testing.T) {
	cases := []struct{ in, want string }{
		{"SELECT * FROM drama WHERE book_id = ?", "SELECT * FROM drama WHERE book_id = $1"},
		{"WHERE a=? AND b=? AND c=?", "WHERE a=$1 AND b=$2 AND c=$3"},
		{"WHERE note = '?' AND id = ?", "WHERE note = '?' AND id = $1"},
		{"WHERE title LIKE ? ESCAPE '\\'", "WHERE title LIKE $1 ESCAPE '\\'"},
		{"SELECT 1", "SELECT 1"},
		{"WHERE INSTR(','||tags_en||',', ','||?||',') > 0", "WHERE INSTR(','||tags_en||',', ','||$1||',') > 0"},
	}
	for _, c := range cases {
		if got := rebind(c.in); got != c.want {
			t.Errorf("rebind(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestIsPostgres(t *testing.T) {
	yes := []string{
		"postgres://u:p@host/db",
		"postgresql://u:p@host/db?sslmode=require",
		"host=localhost dbname=dramabox",
		"POSTGRES://UPPER",
	}
	no := []string{"", "dramabox.db", ":memory:", "C:\\data\\dramabox.db", "./relative.db"}
	for _, dsn := range yes {
		if !IsPostgres(dsn) {
			t.Errorf("IsPostgres(%q) = false, want true", dsn)
		}
	}
	for _, dsn := range no {
		if IsPostgres(dsn) {
			t.Errorf("IsPostgres(%q) = true, want false", dsn)
		}
	}
}
