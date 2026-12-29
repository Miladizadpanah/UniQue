package database

import (
	"sync"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"

	"gorm.io/gorm/schema"
)

// Every NOT NULL column must carry a usable default. This is the invariant
// behind the Sanaei-backup import failure: AutoMigrate ADDs a missing column
// to an existing (populated) table, and SQLite refuses
// "ADD COLUMN ... NOT NULL" without a non-null DEFAULT — the import died
// with "Cannot add a NOT NULL column with default value NULL" on the first
// such column (nodes.token in a Sanaei-shaped database). Fresh-install
// CREATE TABLE never trips it, which is why it shipped.
//
// Primary keys are exempt: they are created with their table, never added.
func TestEveryNotNullColumnHasADefault(t *testing.T) {
	models := append(allModels(), &model.TunnelMesh{})
	for _, m := range models {
		sch, err := schema.Parse(m, &sync.Map{}, schema.NamingStrategy{})
		if err != nil {
			t.Fatalf("parse %T: %v", m, err)
		}
		for _, f := range sch.FieldsByDBName {
			if f.PrimaryKey || !f.NotNull {
				continue
			}
			if f.HasDefaultValue && (f.DefaultValue != "" || f.DefaultValueInterface != nil) {
				continue
			}
			t.Errorf("%s.%s is NOT NULL without a default — importing a database whose %s table lacks this column will fail in AutoMigrate",
				sch.Table, f.DBName, sch.Table)
		}
	}
}
