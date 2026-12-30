package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestMigrationDangerJudgesDeployStatements(t *testing.T) {
	for _, tt := range []struct {
		name string
		sql  string
		want bool
		stmt string
	}{
		{"create table", "CREATE TABLE users (id int);", false, ""},
		{"add column", "ALTER TABLE users ADD COLUMN name text;", false, ""},
		{"create index", "CREATE INDEX users_name ON users (name);", false, ""},
		{"insert row", "INSERT INTO users (id, name) VALUES (1, 'a');", false, ""},
		{"foreign key cascade", "CREATE TABLE orders (user_id int REFERENCES users (id) ON DELETE CASCADE ON UPDATE SET NULL);", false, ""},
		{"comment only", "-- DROP TABLE users;\nCREATE TABLE a (id int);", false, ""},
		{"block comment only", "/* DELETE FROM users; */ CREATE TABLE a (id int);", false, ""},
		{"drop table", "DROP TABLE users;", true, "DROP TABLE users"},
		{"drop column", "ALTER TABLE users DROP COLUMN name;", true, "ALTER TABLE users DROP COLUMN name"},
		{"drop column shorthand", "ALTER TABLE users DROP name;", true, "ALTER TABLE users DROP name"},
		{"drop constraint is safe", "ALTER TABLE users DROP CONSTRAINT users_name;", false, ""},
		{"drop schema", "DROP SCHEMA private;", true, "DROP SCHEMA private"},
		{"drop type", "DROP TYPE mood;", true, "DROP TYPE mood"},
		{"delete from", "DELETE FROM users;", true, "DELETE FROM users"},
		{"truncate", "TRUNCATE TABLE users;", true, "TRUNCATE TABLE users"},
		{"update rows", "UPDATE users SET name = 'x';", true, "UPDATE users SET name = 'x'"},
		{"update after a long join", "WITH x AS (SELECT 1) UPDATE users JOIN a ON a.id = users.id JOIN b ON b.id = a.id JOIN c ON c.id = b.id JOIN d ON d.id = c.id JOIN e ON e.id = d.id JOIN f ON f.id = e.id JOIN g ON g.id = f.id JOIN h ON h.id = g.id JOIN i ON i.id = h.id JOIN j ON j.id = i.id JOIN k ON k.id = j.id JOIN l ON l.id = k.id JOIN m ON m.id = l.id JOIN n ON n.id = m.id SET users.name = 'x';", true, ""},
		{"upsert update", "INSERT INTO users (id) VALUES (1) ON CONFLICT (id) DO UPDATE SET name = 'x';", true, ""},
		{"mysql upsert update", "INSERT INTO users (id) VALUES (1) ON DUPLICATE KEY UPDATE name = 'x';", true, ""},
		{"mysql replace", "REPLACE INTO users (id) VALUES (1);", true, ""},
		{"merge delete", "MERGE INTO users t USING incoming s ON t.id = s.id WHEN MATCHED THEN DELETE;", true, ""},
		{"with delete", "WITH gone AS (DELETE FROM users RETURNING id) SELECT count(*) FROM gone;", true, ""},
		{"column type", "ALTER TABLE users ALTER COLUMN id TYPE bigint;", true, ""},
		{"column type without column keyword", "ALTER TABLE users ALTER id SET DATA TYPE bigint;", true, ""},
		{"column type tsql", "ALTER TABLE users ALTER COLUMN id bigint NOT NULL;", true, ""},
		{"column type mysql", "ALTER TABLE users MODIFY COLUMN id bigint;", true, ""},
		{"set default is safe", "ALTER TABLE users ALTER COLUMN id SET DEFAULT 1;", false, ""},
		{"drop default is safe", "ALTER TABLE users ALTER COLUMN id DROP DEFAULT;", false, ""},
		{"comment hides nothing", "dRoP/* x */tAbLe\nusers;", true, ""},
		{"executable mysql comment", "/*!50000 DROP TABLE users */;", true, ""},
		{"delete across lines", "dElEtE\nFROM users;", true, ""},
		{"quoted identifier", `DELETE FROM "users";`, true, ""},
		{"execute quoted delete", "EXECUTE 'DELETE FROM users';", true, ""},
		{"execute concatenated fragments", "EXECUTE 'DR'||'OP TABLE users';", true, "EXECUTE 'DR'||'OP TABLE users'"},
		{"execute concatenated across comment", "EXECUTE 'DR' || -- gap\n 'OP TABLE users';", true, ""},
		{"execute adjacent quoted literals", "EXECUTE 'DR'\n'OP TABLE users';", true, ""},
		{"execute chr fragments", "EXECUTE chr(68)||chr(82)||chr(79)||chr(80)||' TABLE users';", true, ""},
		{"execute concat function", "EXECUTE concat('DR','OP TABLE users');", true, ""},
		{"static chr in safe insert", "INSERT INTO t VALUES (chr(10));", false, ""},
		{"quoted alter type", "EXECUTE 'ALTER TABLE users ALTER COLUMN id TYPE bigint';", true, ""},
		{"go exec quoted delete", "package migrations\nfunc up(db DB) { db.Exec(\"DELETE FROM users\") }", true, ""},
		{"dollar quote body", "DO $$ BEGIN UPDATE users SET name = 'x'; END $$;", true, ""},
		{"select quoted statement is judged", "SELECT 'DROP TABLE users';", true, ""},
		{"down line", "CREATE TABLE a (id int);\n-- Down\nDROP TABLE a;", false, ""},
		{"goose down", "-- +goose Up\nCREATE TABLE a (id int);\n-- +goose Down\nDELETE FROM a;", false, ""},
		{"goose empty up then down", "-- +goose Up\n-- +goose Down\nDROP TABLE a;", false, ""},
		{"migrate down", "-- +migrate Up\nCREATE TABLE a (id int);\n-- +migrate Down\nDROP TABLE a;", false, ""},
		{"dbmate down", "-- migrate:up\nCREATE TABLE a (id int);\n-- migrate:down\nUPDATE a SET id = 1;", false, ""},
		{"down case and block", "CREATE TABLE a (id int);\n/*\n * DOWN\n */\nDROP TABLE a;", false, ""},
		{"leading down line does not hide", "-- Down\nDROP TABLE a;", true, ""},
		{"leading down block does not hide", "/* Down */\nDROP TABLE a;", true, ""},
		{"leading goose down does not hide", "-- +goose Down\nDROP TABLE a;", true, ""},
		{"trailing down comment does not end deploy", "CREATE TABLE a (id int); -- Down\nDROP TABLE a;", true, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stmt, dangerous, err := migrationDanger([]byte(tt.sql))
			if err != nil {
				t.Fatal(err)
			}
			if dangerous != tt.want {
				t.Fatalf("migrationDanger(%q) = %q, %v; want dangerous=%v", tt.sql, stmt, dangerous, tt.want)
			}
			if tt.stmt != "" && stmt != tt.stmt {
				t.Fatalf("statement = %q, want %q", stmt, tt.stmt)
			}
		})
	}
}

func TestMigrationDangerRefusesWhatItCannotJudge(t *testing.T) {
	for _, tt := range []struct {
		name string
		raw  []byte
	}{
		{"unterminated string", []byte("INSERT INTO t VALUES ('x);")},
		{"unterminated block comment", []byte("DELETE FROM t; /*")},
		{"unterminated dollar quote", []byte("DO $$ BEGIN DELETE FROM t;")},
		{"unterminated quoted identifier", []byte(`DELETE FROM "t;`)},
		{"invalid utf-8", []byte("DELETE FROM t;\xff")},
		{"NUL byte", []byte("DELETE FROM t;\x00")},
		{"wordless quoted identifier", []byte(`"";`)},
		{"digit quoted identifier", []byte(`"123";`)},
		{"hash comment or operator", []byte("SELECT 1 # 2;")},
		{"dynamic chr argument", []byte("EXECUTE chr(68 + 0);")},
		{"dynamic concat argument", []byte("EXECUTE concat('DR', col);")},
		{"dynamic pipe operand", []byte("EXECUTE 'DR' || col;")},
		{"unresolved pipe expression", []byte("SELECT a || b FROM t;")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, _, err := migrationDanger(tt.raw); err == nil {
				t.Fatalf("migrationDanger(%q) = nil error, want it refused", tt.raw)
			}
		})
	}
}

func TestChangedMigrationsJudgesNewAndExistingFiles(t *testing.T) {
	for _, tt := range []struct {
		name      string
		base      map[string]string
		branch    map[string]string
		remove    []string
		changed   []string
		wantWaits []MigrationWait
		unread    bool
	}{
		{
			name:    "new safe migration",
			branch:  map[string]string{"db/migrations/002.sql": "CREATE TABLE a (id int);\n"},
			changed: []string{"db/migrations/002.sql"},
		},
		{
			name:      "new dangerous migration",
			branch:    map[string]string{"db/migrations/002.sql": "DROP TABLE a;\n"},
			changed:   []string{"db/migrations/002.sql"},
			wantWaits: []MigrationWait{{Path: "db/migrations/002.sql", Statement: "DROP TABLE a"}},
		},
		{
			name:      "existing migration always waits",
			base:      map[string]string{"db/migrations/001.sql": "CREATE TABLE a (id int);\n"},
			branch:    map[string]string{"db/migrations/001.sql": "CREATE TABLE a (id int);\nALTER TABLE a ADD COLUMN b text;\n"},
			changed:   []string{"db/migrations/001.sql"},
			wantWaits: []MigrationWait{{Path: "db/migrations/001.sql", Statement: "changes a migration already on the default branch"}},
		},
		{
			name:      "deleted existing migration waits",
			base:      map[string]string{"db/migrations/001.sql": "CREATE TABLE a (id int);\n"},
			remove:    []string{"db/migrations/001.sql"},
			changed:   []string{"db/migrations/001.sql"},
			wantWaits: []MigrationWait{{Path: "db/migrations/001.sql", Statement: "changes a migration already on the default branch"}},
		},
		{
			name:      "existing migration names a dangerous statement",
			base:      map[string]string{"db/migrations/001.sql": "CREATE TABLE a (id int);\n"},
			branch:    map[string]string{"db/migrations/001.sql": "DROP TABLE a;\n"},
			changed:   []string{"db/migrations/001.sql"},
			wantWaits: []MigrationWait{{Path: "db/migrations/001.sql", Statement: "DROP TABLE a"}},
		},
		{
			name:      "unterminated migration waits",
			branch:    map[string]string{"db/migrations/002.sql": "INSERT INTO a VALUES ('x);\n"},
			changed:   []string{"db/migrations/002.sql"},
			wantWaits: []MigrationWait{{Path: "db/migrations/002.sql", Statement: "could not be judged: unterminated quoted text"}},
		},
		{
			name:      "wordless quoted identifier waits",
			branch:    map[string]string{"db/migrations/002.sql": "\"\"\n"},
			changed:   []string{"db/migrations/002.sql"},
			wantWaits: []MigrationWait{{Path: "db/migrations/002.sql", Statement: "could not be judged: quoted identifier holds no words"}},
		},
		{
			name:      "invalid utf-8 waits",
			branch:    map[string]string{"db/migrations/002.sql": "DELETE FROM a;\xff"},
			changed:   []string{"db/migrations/002.sql"},
			wantWaits: []MigrationWait{{Path: "db/migrations/002.sql", Statement: "could not be judged: the file is not valid UTF-8"}},
		},
		{
			name:    "path absent from both branches is ignored",
			branch:  map[string]string{"README.md": "branch\n"},
			changed: []string{"db/migrations/ghost.sql"},
		},
		{
			name:    "file outside folder is ignored",
			branch:  map[string]string{"other/002.sql": "DROP TABLE a;\n"},
			changed: []string{"other/002.sql"},
		},
		{
			name:    "down only dangerous migration is safe",
			branch:  map[string]string{"db/migrations/002.sql": "CREATE TABLE a (id int);\n-- Down\nDROP TABLE a;\n"},
			changed: []string{"db/migrations/002.sql"},
		},
		{
			name:      "down file is judged",
			branch:    map[string]string{"db/migrations/002.down.sql": "DROP TABLE a;\n"},
			changed:   []string{"db/migrations/002.down.sql"},
			wantWaits: []MigrationWait{{Path: "db/migrations/002.down.sql", Statement: "DROP TABLE a"}},
		},
		{
			name:      "down.sql file is judged",
			branch:    map[string]string{"db/migrations/down.sql": "DELETE FROM a;\n"},
			changed:   []string{"db/migrations/down.sql"},
			wantWaits: []MigrationWait{{Path: "db/migrations/down.sql", Statement: "DELETE FROM a"}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := initRepo(t)
			for p, body := range tt.base {
				writeRepoFile(t, repo, p, body)
			}
			if len(tt.base) > 0 {
				commitAs(t, repo, "t", "t@example.com", "base migrations")
			}
			mustGit(t, repo, "checkout", "-q", "-b", "branch")
			for p, body := range tt.branch {
				writeRepoFile(t, repo, p, body)
			}
			for _, p := range tt.remove {
				if err := os.RemoveAll(filepath.Join(repo, p)); err != nil {
					t.Fatal(err)
				}
			}
			commitAs(t, repo, "t", "t@example.com", "branch migrations")
			cfg := &ChecksConfig{Migrations: "db/migrations"}
			got, err := cfg.ChangedMigrations(context.Background(), repo, "main", "branch", tt.changed)
			if err != nil {
				t.Fatal(err)
			}
			if got.Unread != tt.unread || !slices.Equal(got.Waits, tt.wantWaits) {
				t.Fatalf("ChangedMigrations = %+v, want waits %+v unread=%v", got, tt.wantWaits, tt.unread)
			}
		})
	}
}

func TestChangedMigrationsSkipsWithoutAConfiguredFolder(t *testing.T) {
	cfg := &ChecksConfig{}
	got, err := cfg.ChangedMigrations(context.Background(), t.TempDir(), "main", "branch", []string{"db/migrations/001.sql"})
	if err != nil || got.Held() {
		t.Fatalf("ChangedMigrations without migrations = %+v, %v; want nothing", got, err)
	}
}

func TestChangedMigrationsAvoidsGitForNonMigrationChanges(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	cfg := &ChecksConfig{Migrations: "db/migrations"}
	got, err := cfg.ChangedMigrations(context.Background(), t.TempDir(), "main", "branch", []string{"other/b.go"})
	if err != nil || got.Held() {
		t.Fatalf("ChangedMigrations for a non-migration = %+v, %v; want nothing without git", got, err)
	}
}

func TestChangedMigrationsReportsMissingGit(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	cfg := &ChecksConfig{Migrations: "db/migrations"}
	got, err := cfg.ChangedMigrations(context.Background(), t.TempDir(), "main", "branch", []string{"db/migrations/001.sql"})
	if err == nil || !strings.Contains(err.Error(), "finding git") || !got.Unread || len(got.Waits) != 0 {
		t.Fatalf("ChangedMigrations without git = %+v, %v; want Unread and finding git", got, err)
	}
}

func TestChangedMigrationsWaitsOnBranchReadFailure(t *testing.T) {
	repo := initRepo(t)
	cfg := &ChecksConfig{Migrations: "db/migrations"}
	got, err := cfg.ChangedMigrations(context.Background(), repo, "main", "no-such-branch", []string{"db/migrations/001.sql"})
	if err != nil {
		t.Fatal(err)
	}
	want := []MigrationWait{{Path: "db/migrations/001.sql", Statement: "could not be read from the branch"}}
	if !slices.Equal(got.Waits, want) {
		t.Fatalf("ChangedMigrations = %+v, want %+v", got, want)
	}
}

func TestChangedMigrationsWaitsOnSymlinkMigration(t *testing.T) {
	repo := initRepo(t)
	mustGit(t, repo, "checkout", "-q", "-b", "branch")
	mustGit(t, repo, "config", "core.symlinks", "true")
	if err := os.MkdirAll(filepath.Join(repo, "db/migrations"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target.sql", filepath.Join(repo, "db/migrations/001.sql")); err != nil {
		t.Fatal(err)
	}
	commitAs(t, repo, "t", "t@example.com", "branch")
	cfg := &ChecksConfig{Migrations: "db/migrations"}
	got, err := cfg.ChangedMigrations(context.Background(), repo, "main", "branch", []string{"db/migrations/001.sql"})
	if err != nil {
		t.Fatal(err)
	}
	want := []MigrationWait{{Path: "db/migrations/001.sql", Statement: "could not be read: not a regular file on the branch"}}
	if !slices.Equal(got.Waits, want) {
		t.Fatalf("ChangedMigrations = %+v, want %+v", got, want)
	}
}

func TestChangedMigrationsWaitsOnOversizeMigration(t *testing.T) {
	repo := initRepo(t)
	mustGit(t, repo, "checkout", "-q", "-b", "branch")
	writeRepoFile(t, repo, "db/migrations/001.sql", strings.Repeat("a", maxMigrationBytes+1))
	commitAs(t, repo, "t", "t@example.com", "branch")
	cfg := &ChecksConfig{Migrations: "db/migrations"}
	got, err := cfg.ChangedMigrations(context.Background(), repo, "main", "branch", []string{"db/migrations/001.sql"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Waits) != 1 || !strings.Contains(got.Waits[0].Statement, "over the 1048576-byte limit") {
		t.Fatalf("ChangedMigrations = %+v, want the size limit named", got)
	}
}

func TestGitBlobReadError(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "git")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := gitBlob(context.Background(), bin, t.TempDir(), "rev", "p.sql"); err == nil || !strings.Contains(err.Error(), "reading p.sql") {
		t.Fatalf("gitBlob = %v, want a read error naming p.sql", err)
	}
}

func TestChangedMigrationsWaitsWhenTheBaseCannotBeRead(t *testing.T) {
	repo := initRepo(t)
	mustGit(t, repo, "checkout", "-q", "-b", "branch")
	writeRepoFile(t, repo, "db/migrations/001.sql", "CREATE TABLE a (id int);\n")
	commitAs(t, repo, "t", "t@example.com", "branch")
	cfg := &ChecksConfig{Migrations: "db/migrations"}
	got, err := cfg.ChangedMigrations(context.Background(), repo, "no-such-base", "branch", []string{"db/migrations/001.sql"})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Unread || len(got.Waits) != 1 || got.Waits[0].Path != "db/migrations/001.sql" {
		t.Fatalf("ChangedMigrations with an unreadable base = %+v, want the changed file named", got)
	}
}

func TestParseChecksConfigReadsTheMigrationsFolder(t *testing.T) {
	cfg, err := ParseChecksConfig([]byte(`{"protected":["infra"],"migrations":"./db//migrations/"}`))
	if err != nil || cfg.Migrations != "db/migrations" {
		t.Fatalf("cfg = %+v, %v; want migrations db/migrations", cfg, err)
	}
	for _, bad := range []string{`{"migrations":""}`, `{"migrations":"/db"}`, `{"migrations":"../db"}`, `{"migrations":"db/*"}`, `{"migrations":null}`, `{"migrations":"."}`, `{"migrations":{}}`} {
		if _, err := ParseChecksConfig([]byte(bad)); err == nil || !strings.Contains(err.Error(), "migrations") {
			t.Errorf("ParseChecksConfig(%s) = %v, want a migrations error", bad, err)
		}
	}
	if _, err := ParseChecksConfig([]byte(`{"migrations":{}}`)); err == nil || !strings.Contains(err.Error(), "cannot unmarshal") {
		t.Errorf("ParseChecksConfig(object) = %v, want the JSON unmarshal error", err)
	}
}
