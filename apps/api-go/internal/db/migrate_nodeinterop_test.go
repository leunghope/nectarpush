//go:build nodeinterop

package db

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEmbeddedMigrationsMatchPrisma(t *testing.T) {
	const dir = "../../../api/prisma/migrations"
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	embedded, err := LoadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	sqlByName := make(map[string]string, len(embedded))
	for _, m := range embedded {
		sqlByName[m.Name] = m.SQL
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		want, err := os.ReadFile(filepath.Join(dir, name, "migration.sql"))
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := sqlByName[name]; !ok || got != string(want) {
			t.Errorf("missing or stale embedded migration %q", name)
		}
		delete(sqlByName, name)
	}
	for name := range sqlByName {
		t.Errorf("embedded migration %q missing in Prisma", name)
	}
}
