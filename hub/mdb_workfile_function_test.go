package hub_test

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgconn"

	"github.com/greenplum-db/gpupgrade/hub"
)

func TestWorkfileFunctionMigration(t *testing.T) {
	const signature = "mdb_toolkit.gp_workfile_usage_per_query()"
	const body = signature + " RETURNS SETOF gp_toolkit.gp_workfile_usage_per_query LANGUAGE sql SECURITY DEFINER AS $$SELECT * FROM gp_toolkit.gp_workfile_usage_per_query$$"
	const sourceDDL = "CREATE OR REPLACE FUNCTION " + body
	const targetDDL = sourceDDL + "\n"
	const acl = `[{"grantee":"\"report reader\"","grantable":true}]`

	newTransaction := func(t *testing.T) (sqlmock.Sqlmock, *sql.Tx) {
		t.Helper()
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		mock.ExpectBegin()
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
			tx.Rollback()
			db.Close()
		})
		return mock, tx
	}
	definition := func(mock sqlmock.Sqlmock, ddl, grants string) {
		rows := sqlmock.NewRows([]string{"definition", "owner", "comment", "protected", "grants"})
		if ddl != "" {
			rows.AddRow(ddl, `"function owner"`, "'owner''s comment'", false, grants)
		}
		mock.ExpectQuery("SELECT pg_get_functiondef").WillReturnRows(rows)
	}
	columns := func(mock sqlmock.Sqlmock, typ string) {
		mock.ExpectQuery("SELECT a.attname, format_type").WillReturnRows(
			sqlmock.NewRows([]string{"attname", "type"}).AddRow("size", typ))
	}
	exec := func(mock sqlmock.Sqlmock, query string) {
		mock.ExpectExec("^" + regexp.QuoteMeta(query) + "$").WillReturnResult(sqlmock.NewResult(0, 0))
	}
	save := func(t *testing.T, path string) {
		t.Helper()
		mock, tx := newTransaction(t)
		definition(mock, sourceDDL, acl)
		columns(mock, "bigint")
		exec(mock, "DROP FUNCTION "+signature+" RESTRICT")
		if err := hub.SaveAndDropWorkfileFunction(tx, path); err != nil {
			t.Fatal(err)
		}
		mock.ExpectCommit()
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("restore on target, retry and revert on source", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "backup.json")
		save(t, path)
		for _, target := range []bool{true, false} {
			ddl := sourceDDL
			if target {
				ddl = targetDDL
			}
			mock, tx := newTransaction(t)
			columns(mock, "bigint")
			definition(mock, "", "")
			exec(mock, "CREATE FUNCTION "+body)
			exec(mock, "ALTER FUNCTION "+signature+` OWNER TO "function owner"`)
			definition(mock, ddl, `[{"grantee":"PUBLIC"}]`)
			exec(mock, "REVOKE ALL ON FUNCTION "+signature+" FROM PUBLIC")
			exec(mock, "GRANT EXECUTE ON FUNCTION "+signature+` TO "report reader" WITH GRANT OPTION`)
			exec(mock, "COMMENT ON FUNCTION "+signature+" IS 'owner''s comment'")
			definition(mock, ddl, acl)
			if err := hub.RestoreWorkfileFunction(tx, path, target); err != nil {
				t.Fatal(err)
			}
			mock.ExpectCommit()
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			mock, tx = newTransaction(t)
			columns(mock, "bigint")
			definition(mock, ddl, acl)
			if err := hub.RestoreWorkfileFunction(tx, path, target); err != nil {
				t.Fatal(err)
			}
		}
	})
	t.Run("absent function needs no backup", func(t *testing.T) {
		mock, tx := newTransaction(t)
		path := filepath.Join(t.TempDir(), "backup.json")
		definition(mock, "", "")
		if err := hub.SaveAndDropWorkfileFunction(tx, path); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected backup status: %v", err)
		}
	})
	t.Run("dependency blocks removal", func(t *testing.T) {
		mock, tx := newTransaction(t)
		path := filepath.Join(t.TempDir(), "backup.json")
		definition(mock, sourceDDL, acl)
		columns(mock, "bigint")
		dependent := &pgconn.PgError{Code: "2BP01", Message: "dependent view", Detail: "report.active_queries depends on function"}
		mock.ExpectExec(regexp.QuoteMeta("DROP FUNCTION " + signature + " RESTRICT")).WillReturnError(dependent)
		if err := hub.SaveAndDropWorkfileFunction(tx, path); !errors.Is(err, dependent) || !strings.Contains(err.Error(), dependent.Detail) {
			t.Fatalf("expected dependency error, got %v", err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected backup status: %v", err)
		}
	})
	t.Run("delegated grants are detected before removal", func(t *testing.T) {
		mock, tx := newTransaction(t)
		path := filepath.Join(t.TempDir(), "backup.json")
		definition(mock, sourceDDL, `[{"grantee":"\"report reader\"","delegated":true}]`)
		err := hub.SaveAndDropWorkfileFunction(tx, path)
		if err == nil || !strings.Contains(err.Error(), "other than its owner") {
			t.Fatalf("expected a grantor error, got %v", err)
		}
	})
	t.Run("incompatible columns stop restore before create", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "backup.json")
		save(t, path)
		mock, tx := newTransaction(t)
		columns(mock, "integer")
		err := hub.RestoreWorkfileFunction(tx, path, true)
		if err == nil || !strings.Contains(err.Error(), "incompatible") {
			t.Fatalf("expected incompatible view error, got %v", err)
		}
	})
	t.Run("changed function blocks retry", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "backup.json")
		save(t, path)
		mock, tx := newTransaction(t)
		columns(mock, "bigint")
		definition(mock, sourceDDL, "[]")
		err := hub.RestoreWorkfileFunction(tx, path, false)
		if err == nil || !strings.Contains(err.Error(), "differs") {
			t.Fatalf("expected existing function conflict, got %v", err)
		}
	})
}
