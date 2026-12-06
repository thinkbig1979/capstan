// Command firstboot opens a fresh data directory the way production's first
// boot does (cmd/server/main.go: NewWithMigrationsAndEncryptor on DATA_DIR),
// from a binary built by "go build", not "go test". The database package's
// TestFileTemplate_NotUsedOutsideGoTest runs it and reads the migration log:
// database_version=0 means it migrated in place, as production must.
package main

import (
	"fmt"
	"os"

	"github.com/thinkbig1979/capstan/backend/internal/database"
)

func main() {
	db, err := database.NewWithMigrationsAndEncryptor(os.Args[1], nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "open:", err)
		os.Exit(1)
	}
	_ = db.Close()
}
