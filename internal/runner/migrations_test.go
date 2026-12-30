package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestAMigrationThatOnlyAddsThingsDoesNotWait(t *testing.T) {
	for name, sql := range map[string]string{
		"nothing":                  "",
		"comments only":            "-- DROP TABLE a;\n/* DELETE FROM a; /* nested */ DROP TABLE a; */",
		"table":                    "CREATE TABLE a (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, n numeric(10, 2) NOT NULL DEFAULT 0, u bigint REFERENCES app.users (id) ON DELETE CASCADE);",
		"table if missing":         `create table if not exists app."A b" (id int);`,
		"index":                    "CREATE INDEX CONCURRENTLY IF NOT EXISTS i ON a USING gin (lower(n)) WHERE n IS NOT NULL;",
		"unique index":             "CREATE UNIQUE INDEX i ON a (n);",
		"sequence and type":        "CREATE SEQUENCE s OWNED BY a.id; CREATE TYPE mood AS ENUM ('sad', 'ok');",
		"table's own rules":        "CREATE TABLE a (id int, b bit varying(3), n text GENERATED ALWAYS AS (lower(b)) STORED, PRIMARY KEY (id), FOREIGN KEY (id) REFERENCES app.b (id), UNIQUE NULLS NOT DISTINCT (n), CHECK (length(n) > 0));",
		"index with no name":       "CREATE INDEX ON ONLY app.a (n, id DESC) WITH (fillfactor = 70) WHERE (n > 1);",
		"search index":             "CREATE INDEX i ON a USING gin (to_tsvector('english', n));",
		"enum value in its place":  "ALTER TYPE mood ADD VALUE 'ok' BEFORE 'sad';",
		"covering index":           "CREATE INDEX i ON a (id) INCLUDE (n);",
		"keywords before a group":  "CREATE TABLE a (g float(53), e text CHECK (e LIKE '%@%'), i int REFERENCES b ON DELETE SET NULL (i), CHECK (CASE WHEN (g > 1) THEN (i BETWEEN (1) AND (5)) ELSE (i = 0) END), UNIQUE (g) INCLUDE (i));",
		"comment on":               "COMMENT ON TABLE a IS 'it''s; DROP TABLE a;';",
		"enum value":               "ALTER TYPE app.mood ADD VALUE IF NOT EXISTS 'happy';",
		"columns":                  "ALTER TABLE IF EXISTS ONLY a ADD COLUMN IF NOT EXISTS b varchar(20) DEFAULT 'x, y', ADD c int[] DEFAULT ARRAY[1, 2], ADD COLUMN d timestamptz NOT NULL DEFAULT now();",
		"constraints":              "ALTER TABLE a ADD CONSTRAINT k FOREIGN KEY (b) REFERENCES app.b (id) ON DELETE RESTRICT NOT VALID, ADD CHECK (length(n) > 0 AND (n <> '')), ADD UNIQUE (n);",
		"default":                  `ALTER TABLE a ALTER COLUMN b SET DEFAULT now(), ALTER "c" SET DEFAULT 1;`,
		"rows":                     "INSERT INTO a (id, n, at) VALUES (1, 'DELETE FROM a;', now()), (2, NULL, DEFAULT);",
		"rows in a table like pg":  "INSERT INTO app.pages VALUES (1);",
		"rows with a no-op clash":  "INSERT INTO app.a VALUES (1) ON CONFLICT (id, lower(n)) DO NOTHING;",
		"timeouts and transaction": "BEGIN; SET LOCAL lock_timeout = '3s'; SET statement_timeout TO 0; CREATE TABLE a (id int); COMMIT;",
		"no last semicolon":        "CREATE TABLE a (id int)",
		"windows line ends":        "-- +goose Up\r\nCREATE TABLE a (id int);\r\n-- +goose Down\r\nDROP TABLE a;\r\n",
		"goose down":               "-- +goose Up\nCREATE TABLE a (id int);\n-- +goose Down\nDELETE FROM a;",
		"goose blocks":             "-- +goose NO TRANSACTION\n-- +goose Up\n-- +goose StatementBegin\nCREATE TABLE a (id int)\n-- +goose StatementEnd\n",
		"dbmate down":              "-- migrate:up transaction:false\nCREATE TABLE a (id int);\n\n-- migrate:down\nUPDATE a SET id = 1;",
	} {
		t.Run(name, func(t *testing.T) {
			if w := JudgeMigration(MigrationFile{Path: "m/1.sql", Regular: true, SQL: []byte(sql)}); w != nil {
				t.Fatalf("waits for %q, want it to pass", w.Why)
			}
		})
	}
}

func TestAMigrationThatMayLoseOrRewriteDataWaits(t *testing.T) {
	for name, tt := range map[string]struct{ sql, why string }{
		"drop table":                      {"CREATE TABLE b (id int);\nDROP TABLE a;", "DROP TABLE a"},
		"drop schema":                     {"DROP SCHEMA app;", "DROP SCHEMA app"},
		"drop type":                       {"DROP TYPE mood;", "DROP TYPE mood"},
		"drop column":                     {"ALTER TABLE a DROP COLUMN b;", "ALTER TABLE a DROP COLUMN b"},
		"drop after an add":               {"ALTER TABLE a ADD COLUMN c numeric(3, 1), DROP b;", "ALTER TABLE a ADD COLUMN c numeric(3, 1), DROP b"},
		"column type":                     {"ALTER TABLE a ALTER COLUMN b TYPE bigint;", "ALTER TABLE a ALTER COLUMN b TYPE bigint"},
		"column type, long form":          {"ALTER TABLE a ALTER b SET DATA TYPE bigint;", "ALTER TABLE a ALTER b SET DATA TYPE bigint"},
		"drop constraint":                 {"ALTER TABLE a DROP CONSTRAINT k;", "ALTER TABLE a DROP CONSTRAINT k"},
		"rename":                          {"ALTER TABLE a RENAME TO b;", "ALTER TABLE a RENAME TO b"},
		"key whose deletes cascade":       {"ALTER TABLE a ADD FOREIGN KEY (b) REFERENCES b (id) ON DELETE CASCADE;", "ALTER TABLE a ADD FOREIGN KEY (b) REFERENCES b (id) ON DELETE CASCADE"},
		"key whose deletes clear":         {"ALTER TABLE a ADD FOREIGN KEY (b) REFERENCES b (id) ON DELETE SET NULL;", "ALTER TABLE a ADD FOREIGN KEY (b) REFERENCES b (id) ON DELETE SET NULL"},
		"enum value renamed":              {"ALTER TYPE mood RENAME VALUE 'a' TO 'b';", "ALTER TYPE mood RENAME VALUE 'a' TO 'b'"},
		"delete":                          {"DELETE FROM a;", "DELETE FROM a"},
		"truncate":                        {"TRUNCATE a;", "TRUNCATE a"},
		"update":                          {"UPDATE a SET b = 1;", "UPDATE a SET b = 1"},
		"merge":                           {"MERGE INTO a USING b ON a.id = b.id WHEN MATCHED THEN DELETE;", "MERGE INTO a USING b ON a.id = b.id WHEN MATCHED THEN DELETE"},
		"delete in a WITH":                {"WITH g AS (DELETE FROM a RETURNING id) SELECT 1;", "WITH g AS (DELETE FROM a RETURNING id) SELECT 1"},
		"upsert":                          {"INSERT INTO a VALUES (1) ON CONFLICT (id) DO UPDATE SET b = 1;", "INSERT INTO a VALUES (1) ON CONFLICT (id) DO UPDATE SET b = 1"},
		"upsert after a no-op":            {"INSERT INTO a VALUES (1) ON CONFLICT DO NOTHING RETURNING wipe();", "INSERT INTO a VALUES (1) ON CONFLICT DO NOTHING RETURNING wipe()"},
		"rows from a query":               {"INSERT INTO a WITH g AS (DELETE FROM b RETURNING id) SELECT id FROM g;", "INSERT INTO a WITH g AS (DELETE FROM b RETURNING id) SELECT id FROM g"},
		"rows calling a function":         {"INSERT INTO a (id) VALUES (wipe());", "INSERT INTO a (id) VALUES (wipe())"},
		"rows calling a quoted function":  {`INSERT INTO a VALUES ("now"());`, `INSERT INTO a VALUES ("now"())`},
		"rows calling a schema's own now": {"INSERT INTO a VALUES (app.now());", "INSERT INTO a VALUES (app.now())"},
		"default calling a function":      {"ALTER TABLE a ADD COLUMN b int DEFAULT wipe();", "ALTER TABLE a ADD COLUMN b int DEFAULT wipe()"},
		"a function called after a name":  {"ALTER TABLE a ADD CHECK (app.wipe(b));", "ALTER TABLE a ADD CHECK (app.wipe(b))"},
		"table whose default calls":       {"CREATE TABLE b (id int, n int DEFAULT wipe());", "CREATE TABLE b (id int, n int DEFAULT wipe())"},
		"table whose check calls":         {"CREATE TABLE b (id int CHECK (wipe() > 0));", "CREATE TABLE b (id int CHECK (wipe() > 0))"},
		"table copying another's rules":   {"CREATE TABLE b (n int, LIKE a INCLUDING ALL);", "CREATE TABLE b (n int, LIKE a INCLUDING ALL)"},
		"a function named include":        {"ALTER TABLE a ADD CHECK (include(id));", "ALTER TABLE a ADD CHECK (include(id))"},
		"view":                            {"CREATE VIEW v AS SELECT id FROM a WHERE wipe() > 0 WITH CHECK OPTION;", "CREATE VIEW v AS SELECT id FROM a WHERE wipe() > 0 WITH CHECK OPTION"},
		"extension":                       {"CREATE EXTENSION IF NOT EXISTS dblink;", "CREATE EXTENSION IF NOT EXISTS dblink"},
		"rows in Postgres's own table":    {"INSERT INTO pg_proc (proname) VALUES ('vector');", "INSERT INTO pg_proc (proname) VALUES ('vector')"},
		"rows in its table, quoted":       {`INSERT INTO "pg_catalog"."pg_proc" VALUES (1);`, `INSERT INTO "pg_catalog"."pg_proc" VALUES (1)`},
		"clash found by a function":       {"INSERT INTO a VALUES (1) ON CONFLICT ((wipe(1))) DO NOTHING;", "INSERT INTO a VALUES (1) ON CONFLICT ((wipe(1))) DO NOTHING"},
		"rows read by a query":            {"INSERT INTO a VALUES ((SELECT n FROM v));", "INSERT INTO a VALUES ((SELECT n FROM v))"},
		"rows read from a table":          {"INSERT INTO a VALUES (1), ((TABLE v));", "INSERT INTO a VALUES (1), ((TABLE v))"},
		"index calling a function":        {"CREATE INDEX i ON a (wipe(id));", "CREATE INDEX i ON a (wipe(id))"},
		"index filter calling a function": {"CREATE UNIQUE INDEX i ON a USING btree (id) WHERE app.wipe(id);", "CREATE UNIQUE INDEX i ON a USING btree (id) WHERE app.wipe(id)"},
		"a function named key":            {"ALTER TABLE a ADD CHECK (key(id));", "ALTER TABLE a ADD CHECK (key(id))"},
		"a function named identity":       {"ALTER TABLE a ADD CHECK (identity(id));", "ALTER TABLE a ADD CHECK (identity(id))"},
		"more than an enum value":         {"ALTER TYPE mood ADD VALUE 'ok' AFTER 'sad' wipe();", "ALTER TYPE mood ADD VALUE 'ok' AFTER 'sad' wipe()"},
		"new schema":                      {"CREATE SCHEMA IF NOT EXISTS app;", "CREATE SCHEMA IF NOT EXISTS app"},
		"select":                          {"SELECT wipe();", "SELECT wipe()"},
		"table from a query":              {"CREATE TABLE b AS SELECT 1;", "CREATE TABLE b AS SELECT 1"},
		"table with columns from a query": {"CREATE TABLE b (id) AS SELECT wipe();", "CREATE TABLE b (id) AS SELECT wipe()"},
		"schema with contents":            {"CREATE SCHEMA s CREATE TABLE a (id int);", "CREATE SCHEMA s CREATE TABLE a (id int)"},
		"replaced view":                   {"CREATE OR REPLACE VIEW v AS SELECT 1;", "CREATE OR REPLACE VIEW v AS SELECT 1"},
		"execute":                         {"EXECUTE 'DR' || 'OP TABLE a';", "EXECUTE 'DR' || 'OP TABLE a'"},
		"another setting":                 {"SET standard_conforming_strings = off;", "SET standard_conforming_strings = off"},
		"a quoted keyword":                {`"CREATE" TABLE a (id int);`, `"CREATE" TABLE a (id int)`},
		"unbalanced":                      {"CREATE TABLE a (id int;", "CREATE TABLE a (id int"},
		"comment, case and lines":         {"dRoP/* x */tAbLe\n\ta;", "dRoP/* x */tAbLe a"},
		"after a comment that nests":      {"/* /* */ */ DROP TABLE a;", "DROP TABLE a"},
		"after a quote in a name":         {`CREATE TABLE "a""; --" (id int); DROP TABLE a;`, "DROP TABLE a"},

		"down marker alone":            {"-- +goose Down\nDROP TABLE a;", "DROP TABLE a"},
		"bare down comment":            {"-- +goose Up\nCREATE TABLE a (id int);\n-- Down\nDROP TABLE a;", "DROP TABLE a"},
		"another tool's down":          {"-- +goose Up\nCREATE TABLE a (id int);\n-- migrate:down\nDROP TABLE a;", "DROP TABLE a"},
		"down spelled another way":     {"-- +goose Up\n-- +goose down\nDROP TABLE a;", "DROP TABLE a"},
		"indented down":                {"-- migrate:up\n -- migrate:down\nDROP TABLE a;", "DROP TABLE a"},
		"down in a block comment":      {"-- migrate:up\n/* -- migrate:down */ DROP TABLE a;", "DROP TABLE a"},
		"statement open at the down":   {"-- migrate:up\nDROP TABLE a\n-- migrate:down\n", "DROP TABLE a"},
		"goose block, no semicolon":    {"-- +goose Up\n-- +goose StatementBegin\nCREATE INDEX i ON a (b)\n-- +goose StatementEnd\n-- +goose StatementBegin\nDROP TABLE a\n-- +goose StatementEnd\n", "DROP TABLE a"},
		"two tools' up":                {"-- migrate:up\n-- +goose Up\n-- migrate:down\nDROP TABLE a;", "could not be judged: line 2: more than one Up marker"},
		"up again below the down":      {"-- +goose Up\n-- +goose Down\n-- +goose Up\nDROP TABLE a;", "could not be judged: line 2: an Up marker follows the Down marker"},
		"goose filling in the values":  {"-- +goose Up\n-- +goose ENVSUB ON\nCOMMENT ON TABLE a IS '${X}';", "could not be judged: line 2: goose fills in environment variables"},
		"dollar quotes":                {"DO $$ BEGIN DELETE FROM a; END $$;", "could not be judged: line 1: '$' outside quotes"},
		"a statement before a doubt":   {"DROP TABLE a;\nDO $$ $$;", "DROP TABLE a"},
		"hash":                         {"CREATE TABLE a (id int); # DROP TABLE a;", "could not be judged: line 1: '#' outside quotes"},
		"psql command":                 {"\\i other.sql", "could not be judged: line 1: '\\\\' outside quotes"},
		"a space that is not a space":  {"DROP\u00a0TABLE a;", "could not be judged: line 1: '\\u00a0' outside quotes"},
		"escape string":                {`COMMENT ON TABLE a IS E'\'; DROP TABLE a; --';`, "could not be judged: line 1: a string with a prefix, such as E''"},
		"backslash before a quote":     {`COMMENT ON TABLE a IS '\'; DROP TABLE a; --';`, "could not be judged: line 1: a backslash before a quote"},
		"open string":                  {"INSERT INTO a VALUES ('x);", "could not be judged: line 1: a quote that never ends"},
		"open name":                    {`CREATE TABLE "a (id int);`, "could not be judged: line 1: a quote that never ends"},
		"open comment":                 {"CREATE TABLE a (id int); /* /* */", "could not be judged: line 1: a block comment that never ends"},
		"comment line in a string":     {"COMMENT ON TABLE a IS '\n-- +goose Down\n';", "could not be judged: line 1: a line starting with -- inside quoted text"},
		"comment line in a comment":    {"/*\n-- migrate:up */", "could not be judged: line 1: a line starting with -- inside a block comment"},
		"lone carriage return":         {"-- x\rDROP TABLE a;", "could not be judged: holds a NUL or a lone carriage return"},
		"NUL":                          {"CREATE TABLE a (id int);\x00", "could not be judged: holds a NUL or a lone carriage return"},
		"not UTF-8":                    {"-- \xff", "could not be judged: not valid UTF-8"},
		"too long to have been cut":    {strings.Repeat(" ", maxMigrationBytes+1), "could not be judged: over 524288 bytes"},
		"a Go migration, not SQL text": {"package migrations", "package migrations"},
	} {
		t.Run(name, func(t *testing.T) {
			w := JudgeMigration(MigrationFile{Path: "m/1.sql", Regular: true, SQL: []byte(tt.sql)})
			if w == nil || *w != (MigrationWait{"m/1.sql", tt.why}) {
				t.Fatalf("got %+v, want it to wait for %q", w, tt.why)
			}
		})
	}
}

func TestALongAlterTableNamesTheActionThatWaits(t *testing.T) {
	sql := "ALTER TABLE accounts " + strings.Repeat("ADD COLUMN a_long_column_name text, ", 10) + "DROP COLUMN email;"
	w := JudgeMigration(MigrationFile{Path: "m/1.sql", Regular: true, SQL: []byte(sql)})
	if w == nil || !strings.HasPrefix(w.Why, "ALTER TABLE accounts ADD") || !strings.HasSuffix(w.Why, "… DROP COLUMN email") {
		t.Fatalf("got %+v, want the table and the dropped column named", w)
	}
	w = JudgeMigration(MigrationFile{Path: "m/1.sql", Regular: true, SQL: []byte("ALTER TABLE a DROP b" + strings.Repeat(", ADD COLUMN a_long_column_name text", 10))})
	if w == nil || strings.Count(w.Why, "DROP b") != 1 || len(w.Why) > maxMigrationWhy+len("…") {
		t.Fatalf("got %+v, want the statement once, cut to length", w)
	}
}

func TestGolangMigrateKeepsItsRollbackInItsOwnFile(t *testing.T) {
	const add, drop = "CREATE TABLE a (id int);", "DROP TABLE a;"
	for name, tt := range map[string]struct {
		path, sql string
		waits     bool
	}{
		"up file":                       {"m/1_a.up.sql", add, false},
		"up file that drops":            {"m/1_a.up.sql", drop, true},
		"up file with another's marker": {"m/1_a.up.sql", "-- +goose Up\n" + add + "\n-- +goose Down\n" + drop, true},
		"up file of another kind":       {"m/1_a.up.pgsql", "-- +goose Up\n" + add + "\n-- +goose Down\n" + drop, true},
		"folder named like an up file":  {"m.up.d/1.sql", "-- +goose Up\n" + add + "\n-- +goose Down\n" + drop, false},
		"down file":                     {"m/1_a.down.sql", drop, false},
		"down file goose would run":     {"m/1_a.down.sql", "-- +goose Up\n" + drop, true},
		"down file dbmate would run":    {"m/1_a.down.sql", "-- migrate:up\n" + drop, true},
		"file only named down":          {"m/down.sql", drop, true},
	} {
		t.Run(name, func(t *testing.T) {
			if w := JudgeMigration(MigrationFile{Path: tt.path, Regular: true, SQL: []byte(tt.sql)}); (w != nil) != tt.waits {
				t.Fatalf("got %+v, want waits = %v", w, tt.waits)
			}
		})
	}
}

func TestChangedMigrationsReadsBothBranches(t *testing.T) {
	const add = "CREATE TABLE a (id int);\n"
	repo := initRepo(t)
	writeRepoFile(t, repo, "db/m/1.sql", add)
	writeRepoFile(t, repo, "db/m/2.sql", add)
	commitAs(t, repo, "t", "t@example.com", "base")
	mustGit(t, repo, "checkout", "-q", "-b", "branch")
	writeRepoFile(t, repo, "db/m/1.sql", add+add)
	writeRepoFile(t, repo, "db/m/3.sql", add)
	writeRepoFile(t, repo, "db/m/4.sql", "DROP TABLE a;\n")
	writeRepoFile(t, repo, "db/m/[5].sql", "TRUNCATE a;\n")
	writeRepoFile(t, repo, "db/more/7.sql", "DROP TABLE a;\n")
	if err := os.Remove(filepath.Join(repo, "db/m/2.sql")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("3.sql", filepath.Join(repo, "db/m/6.sql")); err != nil {
		t.Fatal(err)
	}
	commitAs(t, repo, "t", "t@example.com", "branch")
	changed := []string{"db/more/7.sql", "db/m/6.sql", "db/m/gone.sql", "db/m/1.sql", "db/m/2.sql", "db/m/3.sql", "db/m/4.sql", "db/m/4.sql", "db/m/[5].sql"}
	const onMain = "changes a migration already on the default branch"

	got := (&ChecksConfig{Migrations: "db/m"}).ChangedMigrations(context.Background(), repo, "main", "branch", changed)
	want := []MigrationWait{{"db/m/1.sql", onMain}, {"db/m/2.sql", onMain}, {"db/m/4.sql", "DROP TABLE a"},
		{"db/m/6.sql", "could not be judged: not a regular file"}, {"db/m/[5].sql", "TRUNCATE a"}}
	if !slices.Equal(got, want) {
		t.Fatalf("ChangedMigrations = %+v, want %+v", got, want)
	}
	for _, c := range []*ChecksConfig{nil, {}} {
		if got := c.ChangedMigrations(context.Background(), repo, "main", "branch", changed); got != nil {
			t.Fatalf("with no folder named, ChangedMigrations = %+v, want none", got)
		}
	}
	for name, revs := range map[string][2]string{"base": {"no-such", "branch"}, "branch": {"main", "no-such"}} {
		got := (&ChecksConfig{Migrations: "db/m"}).ChangedMigrations(context.Background(), repo, revs[0], revs[1], []string{"db/m/3.sql"})
		if len(got) != 1 || !strings.HasPrefix(got[0].Why, "could not be read: ") {
			t.Fatalf("with an unreadable %s, ChangedMigrations = %+v, want the file to wait", name, got)
		}
	}
	t.Setenv("PATH", t.TempDir())
	got = (&ChecksConfig{Migrations: "db/m"}).ChangedMigrations(context.Background(), repo, "main", "branch", []string{"db/m/3.sql"})
	if len(got) != 1 || !strings.HasPrefix(got[0].Why, "could not be read: finding git") {
		t.Fatalf("with no git, ChangedMigrations = %+v, want the file to wait", got)
	}
}

func TestMigrationPathsHoldAFolderReplacedAboveThem(t *testing.T) {
	got := (&ChecksConfig{Migrations: "db/m"}).MigrationPaths([]string{"dbx", "db", "db/m", "db/m2/1.sql"})
	if !slices.Equal(got, []string{"db", "db/m"}) {
		t.Fatalf("MigrationPaths = %q, want the folder and the one above it", got)
	}
}

func TestMigrationNotesNameEveryWait(t *testing.T) {
	if got := migrationNotes(nil); got != nil {
		t.Fatalf("migrationNotes with nothing waiting = %q, want none", got)
	}
	got := strings.Join(migrationNotes([]MigrationWait{{"m/1.sql", "DROP TABLE a"}, {"m/2.sql", "DELETE FROM `b`"}}), "\n")
	for _, want := range []string{"**Migration waits for the owner:**", "- `m/1.sql`: `DROP TABLE a`", "- `m/2.sql`: `` DELETE FROM `b` ``"} {
		if !strings.Contains(got, want) {
			t.Errorf("migrationNotes = %q, want %q", got, want)
		}
	}
}

func TestMigrationNotesStopAtTheirCap(t *testing.T) {
	waits := slices.Repeat([]MigrationWait{{"m/1.sql", "DROP TABLE a"}}, maxMigrationNotes+3)
	got := strings.Join(migrationNotes(waits), "\n")
	if strings.Count(got, "m/1.sql") != maxMigrationNotes || !strings.HasSuffix(got, "\n- and 3 more") {
		t.Fatalf("migrationNotes = %q, want %d named and 3 more", got, maxMigrationNotes)
	}
}

func TestAWaitingMigrationHoldsThePRAndIsNamedInItsBody(t *testing.T) {
	change := ProtectedChange{Migrations: []MigrationWait{{"m/1.sql", "DROP TABLE a"}}}
	if !change.Held() {
		t.Error("Held() = false with a waiting migration, want true")
	}
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, change, nil)
	if err != nil || !strings.Contains(body, "- `m/1.sql`: `DROP TABLE a`") {
		t.Fatalf("PRBody = %v, %q; want the waiting migration named", err, body)
	}
}

func TestParseChecksConfigReadsTheMigrationsFolder(t *testing.T) {
	cfg, err := ParseChecksConfig([]byte(`{"protected":["infra"],"migrations":"./db//migrations/"}`))
	if err != nil || cfg.Migrations != "db/migrations" {
		t.Fatalf("cfg = %+v, %v; want migrations db/migrations", cfg, err)
	}
	for _, bad := range []string{`""`, `"/db"`, `"../db"`, `"db/*"`, `null`, `"."`, `{}`} {
		if _, err := ParseChecksConfig([]byte(`{"migrations":` + bad + `}`)); err == nil || !strings.Contains(err.Error(), "migrations") {
			t.Errorf("migrations %s: err = %v, want a migrations error", bad, err)
		}
	}
}
