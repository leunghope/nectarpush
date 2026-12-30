package dbbackup

import (
	"fmt"
	"strings"
)

// canonicalizeBackup validates the backup's table/column shape, reorders each
// row to the canonical column order and coerces values into canonical Go
// types. It is shared by Parse, Export's self-check and ImportBackup so a
// Backup obtained from Parse or constructed directly obeys the same contract.
func canonicalizeBackup(b *Backup) error {
	if b == nil {
		return fmt.Errorf("backup is nil")
	}
	if b.Header.Type != "header" {
		return fmt.Errorf("backup header is missing or has an invalid type")
	}
	if b.Header.Format != backupFormat {
		return fmt.Errorf("backup header has an unsupported format")
	}
	switch b.Header.Version {
	case backupVersion:
		if b.Legacy {
			return fmt.Errorf("backup header version 2 cannot be marked as legacy")
		}
		if b.LegacySHA256 != "" {
			return fmt.Errorf("backup header version 2 cannot carry a legacy sha256")
		}
	case legacyBackupVersion:
		b.Legacy = true
	default:
		return fmt.Errorf("backup header has an unsupported version")
	}
	if err := validateEngineHeader(b.Header.Engine); err != nil {
		return err
	}
	if len(b.Columns) != len(appTables) {
		return fmt.Errorf("backup must contain exactly %d application tables", len(appTables))
	}
	if len(b.Rows) != len(appTables) {
		return fmt.Errorf("backup must contain exactly %d application tables", len(appTables))
	}

	canonicalRows := make(map[string][]record, len(appTables))
	canonicalColumns := make(map[string][]string, len(appTables))
	for _, table := range appTables {
		actualColumns, ok := b.Columns[table]
		if !ok {
			return fmt.Errorf("backup is missing table %s", table)
		}
		expectedColumns := tableColumns[table]
		if !sameColumnSet(expectedColumns, actualColumns) {
			return fmt.Errorf("table %s: column set does not match the backup contract", table)
		}
		inputIndex := make(map[string]int, len(actualColumns))
		for i, name := range actualColumns {
			inputIndex[name] = i
		}
		rows, ok := b.Rows[table]
		if !ok {
			return fmt.Errorf("backup is missing table %s rows", table)
		}
		canonicalColumns[table] = append([]string(nil), expectedColumns...)
		outRows := make([]record, len(rows))
		spec := contractByTable[table]
		for rowIndex := range rows {
			row := rows[rowIndex]
			if row.Type != "" && row.Type != "row" {
				return fmt.Errorf("table %s row %d: invalid row type", table, rowIndex+1)
			}
			if row.Table != "" && row.Table != table {
				return fmt.Errorf("table %s row %d: row belongs to another table", table, rowIndex+1)
			}
			if len(row.Values) != len(expectedColumns) {
				return fmt.Errorf("table %s row %d: value count does not match column count", table, rowIndex+1)
			}
			values := make([]any, len(expectedColumns))
			for i, column := range spec.Columns {
				raw := row.Values[inputIndex[column.Name]]
				value, err := coerceCanonicalValue(table, column, raw)
				if err != nil {
					return fmt.Errorf("table %s row %d: %w", table, rowIndex+1, err)
				}
				values[i] = value
			}
			row.Type = "row"
			row.Table = table
			row.Values = values
			outRows[rowIndex] = row
		}
		canonicalRows[table] = outRows
	}
	b.Columns = canonicalColumns
	b.Rows = canonicalRows
	return nil
}

func validateEngineHeader(engine string) error {
	switch engine {
	case "sqlite", "mysql", "postgres":
		return nil
	default:
		return fmt.Errorf("backup header has an unsupported database engine")
	}
}

// validateBackup enforces the full value, row-count, uniqueness and
// foreign-key contract. Errors identify table, row number and column or
// constraint name, never the offending value.
func validateBackup(b *Backup) error {
	if err := canonicalizeBackup(b); err != nil {
		return err
	}

	totalRows := 0
	for _, table := range appTables {
		rows := b.Rows[table]
		totalRows += len(rows)
		spec := contractByTable[table]
		for rowIndex, row := range rows {
			for i, column := range spec.Columns {
				if err := validateCanonicalValue(table, column, row.Values[i]); err != nil {
					return fmt.Errorf("table %s row %d: %w", table, rowIndex+1, err)
				}
			}
		}
	}
	if totalRows == 0 {
		return fmt.Errorf("backup contains no rows")
	}
	if err := validateUniqueRows(b); err != nil {
		return err
	}
	if err := validateForeignKeys(b); err != nil {
		return err
	}
	return nil
}

// validateUniqueRows checks primary keys and every declared UNIQUE
// constraint. SQL NULL semantics apply: a constraint containing NULL never
// conflicts with another row.
func validateUniqueRows(b *Backup) error {
	for _, table := range appTables {
		rows := b.Rows[table]
		columns := tableColumns[table]
		index := make(map[string]int, len(columns))
		for i, name := range columns {
			index[name] = i
		}

		pkColumns := primaryKeys[table]
		seenPK := make(map[string]bool, len(rows))
		pkIndexes := make([]int, len(pkColumns))
		for i, name := range pkColumns {
			pkIndexes[i] = index[name]
		}
		for rowIndex, row := range rows {
			keyValues := make([]any, len(pkIndexes))
			for i, colIndex := range pkIndexes {
				keyValues[i] = row.Values[colIndex]
			}
			key := tupleKey(keyValues)
			if seenPK[key] {
				return fmt.Errorf("table %s row %d: duplicate primary key (%s)", table, rowIndex+1, strings.Join(pkColumns, ", "))
			}
			seenPK[key] = true
		}

		for _, constraint := range uniqueConstraints[table] {
			seen := make(map[string]bool, len(rows))
			constraintIndexes := make([]int, len(constraint))
			for i, name := range constraint {
				constraintIndexes[i] = index[name]
			}
			for rowIndex, row := range rows {
				keyValues := make([]any, len(constraintIndexes))
				hasNull := false
				for i, colIndex := range constraintIndexes {
					keyValues[i] = row.Values[colIndex]
					if keyValues[i] == nil {
						hasNull = true
					}
				}
				if hasNull {
					continue
				}
				key := tupleKey(keyValues)
				if seen[key] {
					return fmt.Errorf("table %s row %d: duplicate value for unique constraint (%s)", table, rowIndex+1, strings.Join(constraint, ", "))
				}
				seen[key] = true
			}
		}
	}
	return nil
}

// validateForeignKeys checks referential closure inside the backup so a
// backup can never produce a target with dangling references.
func validateForeignKeys(b *Backup) error {
	parentKeys := make(map[string]map[string]bool)
	for _, table := range appTables {
		for _, fk := range foreignKeys[table] {
			cacheKey := fk.RefTable + "(" + strings.Join(fk.RefColumns, ",") + ")"
			if _, ok := parentKeys[cacheKey]; ok {
				continue
			}
			columns := tableColumns[fk.RefTable]
			index := make(map[string]int, len(columns))
			for i, name := range columns {
				index[name] = i
			}
			refIndexes := make([]int, len(fk.RefColumns))
			for i, name := range fk.RefColumns {
				refIndexes[i] = index[name]
			}
			set := make(map[string]bool)
			for _, row := range b.Rows[fk.RefTable] {
				values := make([]any, len(refIndexes))
				hasNull := false
				for i, colIndex := range refIndexes {
					values[i] = row.Values[colIndex]
					if values[i] == nil {
						hasNull = true
					}
				}
				if !hasNull {
					set[tupleKey(values)] = true
				}
			}
			parentKeys[cacheKey] = set
		}
	}

	for _, table := range appTables {
		columns := tableColumns[table]
		index := make(map[string]int, len(columns))
		for i, name := range columns {
			index[name] = i
		}
		for _, fk := range foreignKeys[table] {
			childIndexes := make([]int, len(fk.Columns))
			for i, name := range fk.Columns {
				childIndexes[i] = index[name]
			}
			cacheKey := fk.RefTable + "(" + strings.Join(fk.RefColumns, ",") + ")"
			set := parentKeys[cacheKey]
			for rowIndex, row := range b.Rows[table] {
				values := make([]any, len(childIndexes))
				hasNull := false
				for i, colIndex := range childIndexes {
					values[i] = row.Values[colIndex]
					if values[i] == nil {
						hasNull = true
					}
				}
				if hasNull {
					continue
				}
				if !set[tupleKey(values)] {
					return fmt.Errorf("table %s row %d: foreign key (%s) references a missing %s row",
						table, rowIndex+1, strings.Join(fk.Columns, ", "), fk.RefTable)
				}
			}
		}
	}
	return nil
}

// sameColumnSet reports whether actual contains exactly the expected column
// names, once each, in any order.
func sameColumnSet(expected, actual []string) bool {
	if len(expected) != len(actual) {
		return false
	}
	want := make(map[string]bool, len(expected))
	for _, column := range expected {
		want[column] = true
	}
	seen := make(map[string]bool, len(actual))
	for _, column := range actual {
		if seen[column] || !want[column] {
			return false
		}
		seen[column] = true
	}
	return true
}
