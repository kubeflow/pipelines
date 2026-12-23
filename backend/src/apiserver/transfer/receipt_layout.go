// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

package transfer

import (
	"fmt"

	"gorm.io/gorm"
)

// MySQLReceiptLayout describes the released and native receipt table variants.
// Zero widths describe a table that has not been created yet.
type MySQLReceiptLayout struct {
	SourceWidth     int
	NamePrefixWidth int
}

// InspectMySQLReceiptLayout checks a receipt table before startup or import
// uses its existing layout. It does not modify the catalog.
func InspectMySQLReceiptLayout(db *gorm.DB) (MySQLReceiptLayout, error) {
	var columns []struct {
		Name, DataType, Nullable, ColumnKey string
		Width                               int
		HasDefault, IsGenerated             bool
	}
	if err := db.Raw(`SELECT COLUMN_NAME AS name, DATA_TYPE AS data_type, IS_NULLABLE AS nullable,
		COLUMN_KEY AS column_key, COALESCE(CHARACTER_MAXIMUM_LENGTH, 0) AS width,
		COLUMN_DEFAULT IS NOT NULL AS has_default, COALESCE(GENERATION_EXPRESSION, '') <> '' AS is_generated
		FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='transfer_receipts'`).Scan(&columns).Error; err != nil {
		return MySQLReceiptLayout{}, fmt.Errorf("inspect transfer_receipts: %w", err)
	}
	if len(columns) == 0 {
		return MySQLReceiptLayout{}, nil
	}
	required := map[string]int{"Key": 64, "Namespace": 63, "Kind": 32, "SourceID": 191, "TargetID": 191, "Digest": 64}
	var layout MySQLReceiptLayout
	for _, column := range columns {
		expected, managed := required[column.Name]
		if !managed && column.Name != "Source" && column.Name != "NamePrefix" {
			// Receipt writes omit installation-specific columns. Preserve them if
			// MySQL can supply a value without changing receipt key semantics.
			if column.ColumnKey == "PRI" || (column.Nullable != "YES" && !column.HasDefault && !column.IsGenerated) {
				return MySQLReceiptLayout{}, fmt.Errorf("cannot omit extra transfer_receipts.%s column in receipt inserts", column.Name)
			}
			continue
		}
		if column.DataType != "varchar" || column.Nullable != "NO" || (column.ColumnKey == "PRI") != (column.Name == "Key") {
			return MySQLReceiptLayout{}, fmt.Errorf("unsupported transfer_receipts.%s definition", column.Name)
		}
		switch column.Name {
		case "Source":
			if column.Width != 36 && column.Width != 64 {
				return MySQLReceiptLayout{}, fmt.Errorf("unsupported transfer_receipts.Source width %d", column.Width)
			}
			layout.SourceWidth = column.Width
		case "NamePrefix":
			if column.Width != 128 {
				return MySQLReceiptLayout{}, fmt.Errorf("unsupported transfer_receipts.NamePrefix width %d", column.Width)
			}
			layout.NamePrefixWidth = column.Width
		default:
			if expected != column.Width {
				return MySQLReceiptLayout{}, fmt.Errorf("unsupported transfer_receipts.%s width %d", column.Name, column.Width)
			}
			delete(required, column.Name)
		}
	}
	if len(required) > 0 || layout.SourceWidth == 0 {
		return MySQLReceiptLayout{}, fmt.Errorf("transfer_receipts is missing required columns")
	}
	return layout, nil
}
