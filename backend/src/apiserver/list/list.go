// Copyright 2018 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package list contains types and methods for performing ListXXX operations. In
// particular, the package exports the Options struct, which can be used for
// applying listing, filtering and pagination logic.
package list

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strings"

	sq "github.com/Masterminds/squirrel"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/filter"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
)

const (
	nullOrderingVersion        uint = 1 // 2.18 NULL-last ordering
	storedValueOrderingVersion uint = 2 // requires raw database cursor values
	exactFilterVersion         uint = 3 // older readers overwrite aliases or round int64 filters
)

func orderingTokenPrefix(version uint) string { return fmt.Sprintf("kfp%d:", version) }

var orderingTokenEnvelopePattern = regexp.MustCompile(`^kfp[0-9]+:`)

// token represents a WHERE clause when making a ListXXX query. It can either
// represent a query for an initial set of results, in which page
// SortByFieldValue and KeyFieldValue are nil. If the latter fields are not nil,
// then token represents a query for a subsequent set of results (i.e., the next
// page of results), with the two values pointing to the first record in the
// next set of results.
type token struct {
	// OrderingVersion identifies cursor and filter semantics; it is not an authorization claim.
	OrderingVersion uint `json:",omitempty"`
	// SortByFieldName is the user-facing field name used for pagination state
	// and GetFieldValue lookups. SQL identifiers are validated separately.
	SortByFieldName string
	// SortBySQLColumn is the safe SQL column name used in ORDER BY and WHERE
	// clauses. It is validated before constructing SQL.
	SortBySQLColumn string
	// SortByFieldValue is the value of the sorted field of the next row to be
	// returned.
	SortByFieldValue  interface{}
	SortByFieldPrefix string

	// SortByFieldIsNull is true when the sort field value of the next row is a
	// genuine SQL NULL rather than an absent/invalid field, for nullable
	// columns such as a task with no parent. It exists to disambiguate a legitimate NULL sort value
	// from the "field does not exist" error case: SortByFieldValue is interface{}
	// and its nil is otherwise ambiguous. When true, SortByFieldValue is nil and
	// the row belongs to the NULL block, which always sorts last.
	// The omitempty tag keeps tokens byte-identical to the previous layout when
	// the field is false, which is the common case.
	SortByFieldIsNull bool `json:",omitempty"`

	// KeyFieldName is the name of the primary key for the model being queried.
	KeyFieldName string
	// KeyFieldValue is the value of the sorted field of the next row to be
	// returned.
	KeyFieldValue  interface{}
	KeyFieldPrefix string

	// IsDesc is true if the sorting order should be descending.
	IsDesc bool

	// SortByFieldIsString indicates whether the sort field is a string type.
	// Used to decide whether to apply LOWER() in ORDER BY and WHERE clauses.
	// This avoids relying on the runtime type of SortByFieldValue, which is nil
	// on the first page and therefore cannot be used for type inference.
	SortByFieldIsString bool `json:",omitempty"`

	// ModelName is the table where ***FieldName belongs to.
	ModelName string

	// Filter represents the filtering that should be applied in the query.
	Filter *filter.Filter

	// TagFilters holds tag EQUALS predicates. Callers strip them from Filter
	// because they are applied through tag-table subqueries, so they are
	// carried here to survive token-only pagination. omitempty keeps tokens
	// for unfiltered queries from carrying an empty object.
	TagFilters map[string]string `json:",omitempty"`

	// TagFiltersRecorded is true on every token issued since TagFilters began
	// traveling in the token. Without it, a token for a query that had no tag
	// filters is indistinguishable from a legacy token that predates the field,
	// and both would have to accept tag filters supplied on a later page. The
	// former must reject them, because they would change the result set; the
	// latter must accept them, because resending the filter was the only way to
	// paginate a tag-filtered query before.
	TagFiltersRecorded bool `json:",omitempty"`
}

// identifierPattern matches valid SQL identifier names: start with a letter,
// followed by letters, digits, or underscores, max 128 characters.
// Used to validate pageToken fields before they are used in SQL queries.
var identifierPattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,127}$`)

// validateIdentifierName validates that a field name or table name only contains
// safe characters to prevent SQL injection through pageToken parameters.
func validateIdentifierName(name, fieldType string) error {
	if name == "" {
		return nil // empty names are handled elsewhere
	}
	if !identifierPattern.MatchString(name) {
		return util.NewInvalidInputError(
			"Invalid %s: %q. Field names must start with a letter and contain only letters, numbers, and underscores (max 128 characters)",
			fieldType, name)
	}
	return nil
}

func (t *token) unmarshal(pageToken string) error {
	errorF := func(err error) error {
		return util.NewInvalidInputErrorWithDetails(err, "Invalid page token")
	}
	envelope := orderingTokenEnvelopePattern.FindString(pageToken)
	if envelope != "" {
		if envelope != orderingTokenPrefix(nullOrderingVersion) && envelope != orderingTokenPrefix(storedValueOrderingVersion) && envelope != orderingTokenPrefix(exactFilterVersion) {
			return util.NewPaginationRestartRequiredError()
		}
		pageToken = strings.TrimPrefix(pageToken, envelope)
	}
	b, err := base64.StdEncoding.DecodeString(pageToken)
	if err != nil {
		return errorF(err)
	}

	if err = json.Unmarshal(b, t); err != nil {
		// Older servers could round int64 limits through float64 when
		// reissuing tokens. Restart with the original request's filter.
		if envelope != orderingTokenPrefix(exactFilterVersion) && errors.Is(err, filter.ErrIntegerOutOfRange) {
			return util.NewPaginationRestartRequiredError()
		}
		return errorF(err)
	}

	// The tie-break key identifies a single row. ValidateOrdering rejects
	// structured sort values once the endpoint's model is known.
	switch t.KeyFieldValue.(type) {
	case []any, map[string]any:
		return util.NewInvalidInputError("page token key must be a scalar")
	}

	// Validate all identifier fields to prevent SQL injection attacks.
	// pageToken fields are used to construct SQL queries; unvalidated field names
	// allow injection of arbitrary SQL through the pageToken parameter.
	if err := validateIdentifierName(t.KeyFieldName, "key field name"); err != nil {
		return err
	}
	if t.SortBySQLColumn == "sort_metric_value" {
		return util.NewInvalidInputError("Metric sorting is no longer supported; start a new list request using a run field")
	}
	if err := validateIdentifierName(t.SortByFieldName, "sort field name"); err != nil {
		return err
	}

	if err := validateIdentifierName(t.SortBySQLColumn, "sort SQL column"); err != nil {
		return err
	}
	if err := validateIdentifierName(t.ModelName, "model name"); err != nil {
		return err
	}
	if t.KeyFieldPrefix != "" {
		prefix := strings.TrimSuffix(t.KeyFieldPrefix, ".")
		if err := validateIdentifierName(prefix, "key field prefix"); err != nil {
			return err
		}
	}
	if t.SortByFieldPrefix != "" {
		prefix := strings.TrimSuffix(t.SortByFieldPrefix, ".")
		if err := validateIdentifierName(prefix, "sort field prefix"); err != nil {
			return err
		}
	}

	if t.Filter != nil {
		if err := t.Filter.ValidateKeys(func(segment string) error {
			return validateIdentifierName(segment, "filter key")
		}); err != nil {
			return err
		}
	}

	if envelope != "" && envelope != orderingTokenPrefix(t.OrderingVersion) {
		return util.NewPaginationRestartRequiredError()
	}
	return nil
}

func (t *token) marshal() (string, error) {
	b, err := json.Marshal(t)
	if err != nil {
		return "", util.NewInternalServerError(err, "Failed to serialize page token")
	}
	// return string(b), nil
	return base64.StdEncoding.EncodeToString(b), nil
}

// Options represents options used when making a ListXXX query. In particular,
// it contains information on how to sort and filter results. It also
// encapsulates all the logic required for making the query for an initial set
// of results as well as subsequent pages of results.
type Options struct {
	// Derived from the trusted endpoint model, never serialized as authority.
	orderingVersionRequired bool
	PageSize                int
	// SkipCount, if true, tells the store to skip computing the total
	// count of matching rows and avoid the extra query it requires.
	// Defaults to false, preserving the existing behavior of always
	// computing an accurate count.
	SkipCount bool
	*token
}

func EmptyOptions() *Options {
	return &Options{
		PageSize: math.MaxInt32,
		token:    &token{},
	}
}

// Matches returns true if the sorting and filtering criteria in o matches that
// of the one supplied in opts.
func (o *Options) Matches(opts *Options) bool {
	return o.SortByFieldName == opts.SortByFieldName && o.SortByFieldPrefix == opts.SortByFieldPrefix &&
		o.IsDesc == opts.IsDesc &&
		sameFilter(o.Filter, opts.Filter)
}

// Integer width and concrete slice types are absent from the JSON token.
// Compare the wire criteria if the request uses different Go representations.
func sameFilter(a, b *filter.Filter) bool {
	if reflect.DeepEqual(a, b) {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	left, err := json.Marshal(a)
	if err != nil {
		return false
	}
	right, err := json.Marshal(b)
	return err == nil && bytes.Equal(left, right)
}

// NewOptionsFromToken creates a new Options struct from the passed in token
// which represents the next page of results. An empty nextPageToken will result
// in an error.
func NewOptionsFromToken(nextPageToken string, pageSize int) (*Options, error) {
	if nextPageToken == "" {
		return nil, util.NewInvalidInputError("cannot create list.Options from empty page token")
	}
	pageSize, err := validatePageSize(pageSize)
	if err != nil {
		return nil, err
	}

	t := &token{}
	if err := t.unmarshal(nextPageToken); err != nil {
		return nil, err
	}
	return &Options{PageSize: pageSize, token: t, orderingVersionRequired: orderingTokenEnvelopePattern.MatchString(nextPageToken)}, nil
}

// ValidateOrdering checks compatibility using the endpoint's model, not token model claims.
// An ordinary cursor value cannot prove that the remaining result set contains no NULLs.
func (o *Options) ValidateOrdering(listable Listable) error {
	required := o.minimumOrderingVersion(listable)
	if o.OrderingVersion == exactFilterVersion && !o.orderingVersionRequired {
		return util.NewPaginationRestartRequiredError()
	}
	if o.OrderingVersion > exactFilterVersion || o.OrderingVersion < required {
		return util.NewPaginationRestartRequiredError()
	}
	switch o.SortByFieldValue.(type) {
	case map[string]any, []any:
		return util.NewInvalidInputError("cannot sort by JSON cursor")
	}
	if err := validateSortField(listable, o.SortByFieldName); err != nil {
		return err
	}
	if o.SortBySQLColumn != o.SortByFieldName {
		if err := validateSortField(listable, o.SortBySQLColumn); err != nil {
			return err
		}
	}
	o.orderingVersionRequired = required > 0 || o.OrderingVersion == exactFilterVersion
	return nil
}

func (o *Options) minimumOrderingVersion(listable Listable) uint {
	matches := func(fields ...string) bool {
		for _, field := range fields {
			if strings.EqualFold(field, o.SortByFieldName) || strings.EqualFold(field, o.SortBySQLColumn) {
				return true
			}
		}
		return false
	}
	var protected bool
	switch listable := listable.(type) {
	case *model.Experiment:
		if matches("StorageState") {
			return storedValueOrderingVersion
		}
	case *model.Pipeline:
		protected = matches("Namespace")
	case *model.PipelineVersion:
		protected = matches("Description")
	case *model.Job:
		protected = matches("UpdatedAtInSec")
	case *model.Run:
		if matches("StorageState", "ExperimentUUID", "Namespace", "PipelineRuntimeManifest", "StateHistory") {
			return storedValueOrderingVersion
		}
		protected = !listable.IsRegularField(o.SortByFieldName) || matches("State", "JobUUID", "ScheduledAtInSec", "FinishedAtInSec")
	case *model.Task, model.Task:
		if matches("DisplayName", "StartedInSec", "FinishedInSec", "StatusMetadata", "InputParameters", "OutputParameters", "ScopePath", "LifecycleMessage", "LifecycleCategory") {
			return storedValueOrderingVersion
		}
		protected = matches("Name", "ParentTaskUUID", "StateHistory")
	}
	if protected {
		return nullOrderingVersion
	}
	return 0
}

// JSON columns do not have a portable scalar comparison for the keyset
// predicate. Reject them before the first query and on legacy continuations.
func validateSortField(listable Listable, field string) error {
	switch listable.GetFieldValue(field).(type) {
	case model.JSONData, model.JSONSlice:
		return util.NewInvalidInputError("cannot sort by JSON field %q", field)
	}
	return nil
}

// NewOptions creates a new Options struct for the given listable. It uses
// sorting and filtering criteria parsed from sortBy and filterProto
// respectively.
func NewOptions(listable Listable, pageSize int, sortBy string, filter *filter.Filter) (*Options, error) {
	pageSize, err := validatePageSize(pageSize)
	if err != nil {
		return nil, err
	}

	token := &token{
		KeyFieldName: listable.PrimaryKeyColumnName(),
		ModelName:    listable.GetModelName(),
	}

	// Ignore the case of the letter. Split query string by space.
	queryList := strings.Fields(strings.ToLower(sortBy))
	// Check the query string format.
	if len(queryList) > 2 || (len(queryList) == 2 && queryList[1] != "desc" && queryList[1] != "asc") {
		return nil, util.NewInvalidInputError(
			"Received invalid sort by format %q. Supported format: \"field_name\", \"field_name desc\", or \"field_name asc\"", sortBy)
	}

	token.SortByFieldName = listable.DefaultSortField()
	token.SortBySQLColumn = token.SortByFieldName
	if len(queryList) > 0 {
		n, sqlCol, ok := listable.GetField(queryList[0])
		if ok {
			token.SortByFieldName = n
			token.SortBySQLColumn = sqlCol
		} else {
			return nil, util.NewInvalidInputError("Invalid sorting field: %q on listable type %s", queryList[0], reflect.ValueOf(listable).Elem().Type().Name())
		}
	}
	if err := validateSortField(listable, token.SortByFieldName); err != nil {
		return nil, err
	}
	token.SortByFieldPrefix = listable.GetSortByFieldPrefix(token.SortByFieldName)
	token.KeyFieldPrefix = listable.GetKeyFieldPrefix()

	// Probe the sort field type using the listable instance. SortByFieldName is
	// the user-facing name, which GetFieldValue resolves to the model field
	// value. Include named string types and nullable pointers to them, whose
	// continuation-token values decode as plain strings.
	probeType := reflect.TypeOf(listable.GetFieldValue(token.SortByFieldName))
	if probeType != nil {
		if probeType.Kind() == reflect.Pointer {
			probeType = probeType.Elem()
		}
		token.SortByFieldIsString = probeType.Kind() == reflect.String
	}

	if len(queryList) == 2 {
		token.IsDesc = queryList[1] == "desc"
	}

	// Filtering.
	if filter != nil {
		protected, err := filter.QualifyForPagination(listable.APIToModelFieldMap(), listable.GetModelName(), listable.CaseInsensitiveFields())
		if err != nil {
			return nil, err
		}
		if protected {
			token.OrderingVersion = exactFilterVersion
		}
		token.Filter = filter
	}
	opts := &Options{PageSize: pageSize, token: token}
	required := max(token.OrderingVersion, opts.minimumOrderingVersion(listable))
	opts.orderingVersionRequired = required > 0
	opts.OrderingVersion = max(nullOrderingVersion, required)
	return opts, nil
}

// AddPaginationToSelect adds WHERE clauses with the sorting and pagination criteria in the
// Options o to the supplied SelectBuilder, and returns the new SelectBuilder
// containing these.
// The quote parameter is used to quote SQL identifiers (e.g., table and column names) based on the database dialect.
// If quote is nil, identifiers are not quoted.
// The collation parameter is appended after LOWER() expressions for string sorting and cursor
// comparisons (e.g., `COLLATE "C"` for PostgreSQL, "" for MySQL/SQLite).
func (o *Options) AddPaginationToSelect(sqlBuilder sq.SelectBuilder, quote dialect.QuoteFunction, collation string) sq.SelectBuilder {
	sqlBuilder = o.AddSortingToSelect(sqlBuilder, quote, collation)
	// Add one more item than what is requested.
	sqlBuilder = sqlBuilder.Limit(uint64(o.PageSize + 1))

	return sqlBuilder
}

// qualifyColumn joins an optional table prefix and a column name, quoting each
// part separately with the given quote function. Prefixes are stored in page
// tokens with a trailing dot (e.g. "experiments."), matching the historical
// token layout; the dot is stripped before quoting so the output is
// `"experiments"."Name"` rather than `"experiments."."Name"`.
// lowerWithCollation wraps col in LOWER() and appends the collation clause if non-empty.
func lowerWithCollation(col, collation string) string {
	if collation == "" {
		return fmt.Sprintf("LOWER(%s)", col)
	}
	return fmt.Sprintf("LOWER(%s) %s", col, collation)
}

func qualifyColumn(prefix, column string, quote dialect.QuoteFunction) string {
	prefix = strings.TrimSuffix(prefix, ".")
	if prefix == "" {
		return quote(column)
	}
	return quote(prefix) + "." + quote(column)
}

// AddSortingToSelect adds Order By clause.
// The quote parameter is used to quote SQL identifiers (e.g., table and column names) based on the database dialect.
// The collation parameter is appended after LOWER() expressions for string sorting and cursor
// comparisons to ensure consistent ordering across databases (e.g., `COLLATE "C"` for
// PostgreSQL byte-order sorting, "" for MySQL/SQLite which use their default collation).
func (o *Options) AddSortingToSelect(sqlBuilder sq.SelectBuilder, quote dialect.QuoteFunction, collation string) sq.SelectBuilder {
	if quote == nil {
		panic("quote function must not be nil: caller must provide a dialect-aware identifier quoter")
	}

	sortByFieldNameWithPrefix := qualifyColumn(o.SortByFieldPrefix, o.SortBySQLColumn, quote)
	keyFieldNameWithPrefix := qualifyColumn(o.KeyFieldPrefix, o.KeyFieldName, quote)

	// Qualify the sort field with its model prefix when present.
	// If next row's value is specified, set those values in the clause.
	if o.SortByFieldValue != nil && o.KeyFieldValue != nil {
		// Use SortByFieldIsString (set at Options creation time) to determine field type.
		// Also check the runtime value type as a fallback for tokens created before this field existed.
		_, valueIsString := o.SortByFieldValue.(string)
		isStringField := o.SortByFieldIsString || valueIsString

		strVal, sortValueIsString := o.SortByFieldValue.(string)
		floatVal, sortValueIsFloat := o.SortByFieldValue.(float64)

		sortCol := lowerWithCollation(sortByFieldNameWithPrefix, collation)

		if o.IsDesc {
			if isStringField && sortValueIsString {
				// String field: use LOWER() with collation for case-insensitive comparison.
				// Cursor value is non-NULL. NULL rows sort last, so from a non-NULL
				// cursor we must also include the entire NULL block that follows.
				sqlBuilder = sqlBuilder.
					Where(sq.Or{
						sq.Expr(fmt.Sprintf("%s < %s", sortCol, lowerWithCollation("?", collation)), strVal),
						sq.And{
							sq.Expr(fmt.Sprintf("%s = %s", sortCol, lowerWithCollation("?", collation)), strVal),
							sq.LtOrEq{keyFieldNameWithPrefix: o.KeyFieldValue},
						},
						sq.Expr(sortByFieldNameWithPrefix + " IS NULL"),
					})
			} else if !isStringField && sortValueIsFloat {
				// Numeric field: use bind parameter to preserve full float64 precision and prevent injection.
				// Cursor value is non-NULL. NULL rows sort last, so from a non-NULL
				// cursor we must also include the entire NULL block that follows.
				cursorClause := sq.Or{
					sq.Expr(sortByFieldNameWithPrefix+" < ?", floatVal),
					sq.And{
						sq.Expr(sortByFieldNameWithPrefix+" = ?", floatVal),
						sq.LtOrEq{keyFieldNameWithPrefix: o.KeyFieldValue},
					},
					sq.Expr(sortByFieldNameWithPrefix + " IS NULL"),
				}
				sqlBuilder = sqlBuilder.Where(cursorClause)
			}
		} else {
			if isStringField && sortValueIsString {
				// String field: use LOWER() with collation for case-insensitive comparison.
				// Cursor value is non-NULL. NULL rows sort last, so from a non-NULL
				// cursor we must also include the entire NULL block that follows.
				sqlBuilder = sqlBuilder.
					Where(sq.Or{
						sq.Expr(fmt.Sprintf("%s > %s", sortCol, lowerWithCollation("?", collation)), strVal),
						sq.And{
							sq.Expr(fmt.Sprintf("%s = %s", sortCol, lowerWithCollation("?", collation)), strVal),
							sq.GtOrEq{keyFieldNameWithPrefix: o.KeyFieldValue},
						},
						sq.Expr(sortByFieldNameWithPrefix + " IS NULL"),
					})
			} else if !isStringField && sortValueIsFloat {
				// Numeric field: use bind parameter to preserve full float64 precision and prevent injection.
				// Cursor value is non-NULL. NULL rows sort last, so from a non-NULL
				// cursor we must also include the entire NULL block that follows.
				cursorClause := sq.Or{
					sq.Expr(sortByFieldNameWithPrefix+" > ?", floatVal),
					sq.And{
						sq.Expr(sortByFieldNameWithPrefix+" = ?", floatVal),
						sq.GtOrEq{keyFieldNameWithPrefix: o.KeyFieldValue},
					},
					sq.Expr(sortByFieldNameWithPrefix + " IS NULL"),
				}
				sqlBuilder = sqlBuilder.Where(cursorClause)
			}
		}
	} else if o.SortByFieldIsNull && o.KeyFieldValue != nil {
		// Cursor value is a genuine NULL, from a nil pointer
		// field. All non-NULL rows have already been paged through, so advance
		// within the trailing NULL block using the primary key alone. Direction of
		// the key tie-break follows the sort direction, matching the non-NULL
		// branches above.
		//
		// Fields with value types (string, int64) never get here, because GORM
		// maps SQL NULL to the zero value and GetFieldValue cannot tell them apart.
		keyCursor := sq.Sqlizer(sq.GtOrEq{keyFieldNameWithPrefix: o.KeyFieldValue})
		if o.IsDesc {
			keyCursor = sq.LtOrEq{keyFieldNameWithPrefix: o.KeyFieldValue}
		}
		sqlBuilder = sqlBuilder.Where(sq.And{
			sq.Expr(sortByFieldNameWithPrefix + " IS NULL"),
			keyCursor,
		})
	}

	order := "ASC"
	if o.IsDesc {
		order = "DESC"
	}

	if o.SortBySQLColumn != "" {
		// Place NULL values last regardless of direction using a "(col IS NULL) ASC"
		// leading key. MySQL/PostgreSQL/SQLite all support this boolean expression in
		// ORDER BY, giving deterministic, cross-dialect NULL ordering without relying
		// on NULLS LAST (unsupported by MySQL) or on each database's default NULL
		// placement (which differs between MySQL and PostgreSQL). For NOT NULL columns
		// the expression is a constant 0 and the optimizer can skip it.
		sqlBuilder = sqlBuilder.OrderBy(fmt.Sprintf("(%v IS NULL) ASC", sortByFieldNameWithPrefix))
		// Use SortByFieldIsString to decide whether to wrap with LOWER().
		// Also check runtime value type as fallback for old tokens that lack this field.
		_, valueIsString := o.SortByFieldValue.(string)
		if o.SortByFieldIsString || valueIsString {
			sortCol := lowerWithCollation(sortByFieldNameWithPrefix, collation)
			sqlBuilder = sqlBuilder.OrderBy(fmt.Sprintf("%v %v", sortCol, order))
		} else {
			sqlBuilder = sqlBuilder.OrderBy(fmt.Sprintf("%v %v", sortByFieldNameWithPrefix, order))
		}
	}

	if o.KeyFieldName != "" {
		sqlBuilder = sqlBuilder.OrderBy(fmt.Sprintf("%v %v", keyFieldNameWithPrefix, order))
	}

	return sqlBuilder
}

// AddOrderByToSelect adds only the ORDER BY clauses from the sorting criteria,
// without cursor WHERE clauses or LIMIT. Use this when the rows have already been
// paged by a subquery and only need to be re-sorted for the final result set.
func (o *Options) AddOrderByToSelect(sqlBuilder sq.SelectBuilder, quote dialect.QuoteFunction, collation string) sq.SelectBuilder {
	if quote == nil {
		panic("quote function must not be nil: caller must provide a dialect-aware identifier quoter")
	}
	sortByFieldNameWithPrefix := qualifyColumn(o.SortByFieldPrefix, o.SortBySQLColumn, quote)
	keyFieldNameWithPrefix := qualifyColumn(o.KeyFieldPrefix, o.KeyFieldName, quote)

	order := "ASC"
	if o.IsDesc {
		order = "DESC"
	}

	if o.SortBySQLColumn != "" {
		sqlBuilder = sqlBuilder.OrderBy(fmt.Sprintf("(%v IS NULL) ASC", sortByFieldNameWithPrefix))
		_, valueIsString := o.SortByFieldValue.(string)
		if o.SortByFieldIsString || valueIsString {
			sortCol := lowerWithCollation(sortByFieldNameWithPrefix, collation)
			sqlBuilder = sqlBuilder.OrderBy(fmt.Sprintf("%v %v", sortCol, order))
		} else {
			sqlBuilder = sqlBuilder.OrderBy(fmt.Sprintf("%v %v", sortByFieldNameWithPrefix, order))
		}
	}
	if o.KeyFieldName != "" {
		sqlBuilder = sqlBuilder.OrderBy(fmt.Sprintf("%v %v", keyFieldNameWithPrefix, order))
	}

	return sqlBuilder
}

// AddFilterToSelect adds WHERE clauses with the filtering criteria in the
// Options o to the supplied SelectBuilder, and returns the new SelectBuilder
// containing these.
// The quote parameter is used to quote SQL identifiers (e.g., table and column names) based on the database dialect.
// If quote is nil, identifiers are not quoted.
func (o *Options) AddFilterToSelect(sqlBuilder sq.SelectBuilder, quote dialect.QuoteFunction) sq.SelectBuilder {
	if o.Filter != nil {
		sqlBuilder = o.Filter.AddToSelect(sqlBuilder, quote)
	}

	return sqlBuilder
}

// Scans the one given row into a number, and returns the number.
func ScanRowToTotalSize(rows *sql.Rows) (int, error) {
	var total_size int
	rows.Next()
	err := rows.Scan(&total_size)
	if err != nil {
		return 0, util.NewInternalServerError(err, "Failed to scan row total_size")
	}
	return total_size, nil
}

// Listable is an interface that should be implemented by any resource/model
// that wants to support listing queries.
type Listable interface {
	// PrimaryKeyColumnName returns the primary key for model.
	PrimaryKeyColumnName() string
	// DefaultSortField returns the default field name to be used when sorting list
	// query results.
	DefaultSortField() string
	// APIToModelFieldMap returns a map from field names in the API representation
	// of the model to its corresponding field name in the model itself.
	APIToModelFieldMap() map[string]string
	// GetModelName returns table name used as sort field prefix.
	GetModelName() string
	// Get the prefix of sorting field.
	GetSortByFieldPrefix(string) string
	// Get the prefix of key field.
	GetKeyFieldPrefix() string
	// GetField returns the model field name and safe SQL column name for the
	// given API field name. For regular fields fieldName and sqlColumn are
	// identical. SQL identifiers are validated before query construction.
	GetField(name string) (fieldName string, sqlColumn string, ok bool)
	// Find the value of a given field in a listable object.
	GetFieldValue(name string) interface{}
	// CaseInsensitiveFields returns the set of API field names that should use
	// case-insensitive comparison (LOWER() in SQL, EqualFold in-memory).
	// Only user-facing text fields (name, display_name, description) belong
	// here; identifiers, UUIDs, and enum fields should use exact comparison.
	CaseInsensitiveFields() map[string]struct{}
}

// NextPageToken returns a string that can be used to fetch the subsequent set
// of results using the same listing options in o, starting with listable as the
// first record.
func (o *Options) NextPageToken(listable Listable) (string, error) {
	t, err := o.nextPageToken(listable)
	if err != nil {
		return "", err
	}
	encoded, err := t.marshal()
	if err == nil && o.orderingVersionRequired {
		encoded = orderingTokenPrefix(t.OrderingVersion) + encoded
	}
	return encoded, err
}

func (o *Options) GetSortByFieldValue() interface{} {
	if o.token == nil {
		return nil
	}
	return o.SortByFieldValue
}

// WithSortByFieldValue returns a new Options struct with the specific sort by field value.
// It maintains immutability of the original Options.
func (o *Options) WithSortByFieldValue(val interface{}) *Options {
	newOpts := *o
	if o.token != nil {
		newToken := *o.token
		newToken.SortByFieldValue = val
		newOpts.token = &newToken
	}
	return &newOpts
}

func (o *Options) nextPageToken(listable Listable) (*token, error) {
	elem := reflect.ValueOf(listable).Elem()
	elemName := elem.Type().Name()

	// Typed nil pointers represent nullable columns. Untyped nil indicates an
	// unknown field, not a SQL NULL cursor.
	sortByField, sortByFieldIsNull := nullableFieldValue(listable.GetFieldValue(o.SortByFieldName))
	if sortByField == nil && !sortByFieldIsNull {
		return nil, util.NewInvalidInputError("cannot sort by field %q on type %q", o.SortByFieldName, elemName)
	}

	keyField := elem.FieldByName(listable.PrimaryKeyColumnName())
	if !keyField.IsValid() {
		return nil, util.NewInvalidInputError("type %q does not have key field %q", elemName, o.KeyFieldName)
	}

	return &token{
		OrderingVersion:     max(nullOrderingVersion, o.OrderingVersion),
		SortByFieldName:     o.SortByFieldName,
		SortBySQLColumn:     o.SortBySQLColumn,
		SortByFieldValue:    sortByField,
		SortByFieldIsNull:   sortByFieldIsNull,
		SortByFieldPrefix:   listable.GetSortByFieldPrefix(o.SortByFieldName),
		SortByFieldIsString: o.SortByFieldIsString,
		KeyFieldName:        listable.PrimaryKeyColumnName(),
		KeyFieldValue:       keyField.Interface(),
		KeyFieldPrefix:      listable.GetKeyFieldPrefix(),
		IsDesc:              o.IsDesc,
		Filter:              o.Filter,
		TagFilters:          o.TagFilters,
		TagFiltersRecorded:  true,
		ModelName:           o.ModelName,
	}, nil
}

// nullableFieldValue unwraps a pointer to a scalar, which is how a model exposes
// a nullable column. A nil pointer reports isNull, because once it is boxed in
// an interface{} it no longer compares equal to nil.
func nullableFieldValue(value interface{}) (interface{}, bool) {
	v := reflect.ValueOf(value)
	if v.Kind() != reflect.Pointer {
		return value, false
	}
	switch v.Type().Elem().Kind() {
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		if v.IsNil() {
			return nil, true
		}
		return v.Elem().Interface(), false
	default:
		return value, false
	}
}

const (
	defaultPageSize = 20
	maxPageSize     = 200
)

func validatePageSize(pageSize int) (int, error) {
	if pageSize < 0 {
		return 0, util.NewInvalidInputError("The page size should be greater than 0. Got %d", pageSize)
	}

	if pageSize == 0 {
		// Use default page size if not provided.
		return defaultPageSize, nil
	}

	if pageSize > maxPageSize {
		return maxPageSize, nil
	}

	return pageSize, nil
}
