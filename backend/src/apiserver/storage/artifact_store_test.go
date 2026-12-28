// Copyright 2025 The Kubeflow Authors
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

package storage

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	apiv2 "github.com/kubeflow/pipelines/backend/api/v2/go_client"
	"github.com/kubeflow/pipelines/backend/src/apiserver/common/sql/dialect"
	"github.com/kubeflow/pipelines/backend/src/apiserver/filter"
	"github.com/kubeflow/pipelines/backend/src/apiserver/list"
	"github.com/kubeflow/pipelines/backend/src/apiserver/model"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"github.com/mattn/go-sqlite3"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func strPTR(s string) *string { return &s }

const (
	artifactUUID1 = "a23e4567-e89b-12d3-a456-426655441011"
	artifactUUID2 = "a23e4567-e89b-12d3-a456-426655441012"
	artifactUUID3 = "a23e4567-e89b-12d3-a456-426655441013"
)

// initializeArtifactStore sets up a fake DB and returns an ArtifactStore ready for testing.
func initializeArtifactStore() (*sql.DB, *ArtifactStore) {
	db, testDialect := NewFakeDBOrFatal()
	fakeTime := util.NewFakeTimeForEpoch()
	store := NewArtifactStore(db, fakeTime, util.NewFakeUUIDGeneratorOrFatal(artifactUUID1, nil), testDialect)
	return db, store
}

func TestArtifactAPIFieldMap(t *testing.T) {
	for _, modelField := range (&model.Artifact{}).APIToModelFieldMap() {
		assert.Contains(t, artifactColumns, modelField)
	}
}

func TestCreateArtifact_Success(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	art := &model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Artifact),
		URI:       strPTR("s3://bucket/path/file"),
		Name:      "model.pt",
		Metadata:  model.JSONData(map[string]interface{}{"k": "v"}),
	}

	created, err := store.CreateArtifact(art)
	assert.NoError(t, err)
	assert.Equal(t, artifactUUID1, created.UUID)
	assert.Greater(t, created.CreatedAtInSec, int64(0))
	assert.Equal(t, created.CreatedAtInSec, created.LastUpdateInSec)
	assert.Equal(t, "ns1", created.Namespace)
	assert.Equal(t, model.ArtifactType(apiv2.Artifact_Artifact), created.Type)
	assert.Equal(t, "s3://bucket/path/file", *created.URI)
	assert.Equal(t, artifactURIHash("s3://bucket/path/file"), created.URIHash)
	assert.Equal(t, "model.pt", created.Name)
	assert.Equal(t, "v", created.Metadata["k"])

	// fetch back
	fetched, err := store.GetArtifact(created.UUID)
	assert.NoError(t, err)
	assert.Equal(t, created.UUID, fetched.UUID)
	assert.Equal(t, created.CreatedAtInSec, fetched.CreatedAtInSec)
	assert.Equal(t, created.LastUpdateInSec, fetched.LastUpdateInSec)
	assert.Equal(t, created.Namespace, fetched.Namespace)
	assert.Equal(t, created.Type, fetched.Type)
	assert.Equal(t, created.URI, fetched.URI)
	assert.Equal(t, created.URIHash, fetched.URIHash)
	assert.Equal(t, created.Name, fetched.Name)
	assert.Equal(t, created.Metadata, fetched.Metadata)
}

func TestGetArtifact_NotFound(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()
	_, err := store.GetArtifact(artifactUUID1)
	assert.Equal(t, codes.NotFound, err.(*util.UserError).ExternalStatusCode())
}

func TestGetArtifactsByIDs_Success(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID1, nil)
	art1, err := store.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Artifact),
		URI:       strPTR("s3://bucket/path/art1"),
		Name:      "art1",
	})
	assert.NoError(t, err)

	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID2, nil)
	art2, err := store.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Artifact),
		URI:       strPTR("s3://bucket/path/art2"),
		Name:      "art2",
	})
	assert.NoError(t, err)

	// Fetch batch by IDs including duplicates, empty strings, and non-existent IDs
	batch, err := store.GetArtifactsByIDs([]string{art1.UUID, art2.UUID, art1.UUID, "", "non-existent-id"})
	assert.NoError(t, err)
	assert.Equal(t, 2, len(batch))
	assert.Equal(t, art1.UUID, batch[art1.UUID].UUID)
	assert.Equal(t, "art1", batch[art1.UUID].Name)
	assert.Equal(t, art2.UUID, batch[art2.UUID].UUID)
	assert.Equal(t, "art2", batch[art2.UUID].Name)

	// Empty input returns empty map
	emptyBatch, err := store.GetArtifactsByIDs(nil)
	assert.NoError(t, err)
	assert.Empty(t, emptyBatch)
}

func TestGetArtifactsByIDs_CaseSensitivityAndNOCASE(t *testing.T) {
	// 1. Standard SQLite: case-sensitive matching by default
	dbStandard, storeStandard := initializeArtifactStore()
	defer dbStandard.Close()

	art, err := storeStandard.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Artifact),
		URI:       strPTR("s3://bucket/test"),
		Name:      "test-artifact",
	})
	require.NoError(t, err)

	// Exact match succeeds
	exactBatch, err := storeStandard.GetArtifactsByIDs([]string{art.UUID})
	require.NoError(t, err)
	assert.Equal(t, 1, len(exactBatch))

	// Mixed-case ID fails on exact-matching database
	upperID := "A23E4567-E89B-12D3-A456-426655441011"
	upperBatch, err := storeStandard.GetArtifactsByIDs([]string{upperID})
	require.NoError(t, err)
	assert.Empty(t, upperBatch, "expected no match for mixed-case ID on case-sensitive database")

	// Trailing whitespace fails on exact-matching database
	spaceBatch, err := storeStandard.GetArtifactsByIDs([]string{art.UUID + "   "})
	require.NoError(t, err)
	assert.Empty(t, spaceBatch, "expected no match for trailing-space ID on exact-matching database")

	// 2. Case-insensitive database: SQLite table defined with COLLATE NOCASE
	dbNocase, testDialect := NewFakeDBOrFatal()
	defer dbNocase.Close()
	_, err = dbNocase.Exec("DROP TABLE IF EXISTS " + artifactTableName)
	require.NoError(t, err)
	_, err = dbNocase.Exec(`CREATE TABLE ` + artifactTableName + ` (
		UUID VARCHAR(255) COLLATE NOCASE NOT NULL PRIMARY KEY,
		Namespace VARCHAR(255),
		Name VARCHAR(255),
		Type INTEGER,
		URI VARCHAR(255),
		URIHash VARCHAR(64),
		Description TEXT,
		CreatedAtInSec BIGINT,
		LastUpdateInSec BIGINT,
		Metadata TEXT,
		IdentityKey VARCHAR(255),
		NumberValue DOUBLE PRECISION
	)`)
	require.NoError(t, err)

	storeNocase := NewArtifactStore(dbNocase, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(artifactUUID1, nil), testDialect)
	artNocase, err := storeNocase.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Artifact),
		URI:       strPTR("s3://bucket/test-nocase"),
		Name:      "test-artifact-nocase",
	})
	require.NoError(t, err)

	// On case-insensitive database, mixed-case ID matches
	upperNocaseID := "A23E4567-E89B-12D3-A456-426655441011"
	nocaseBatch, err := storeNocase.GetArtifactsByIDs([]string{upperNocaseID})
	require.NoError(t, err)
	assert.NotEmpty(t, nocaseBatch, "expected mixed-case ID to match on case-insensitive database")
	assert.NotNil(t, nocaseBatch[upperNocaseID])
	assert.Equal(t, artNocase.UUID, nocaseBatch[upperNocaseID].UUID)

	// 3. Mixed-column table: UUID is case-sensitive (BINARY), but Name uses COLLATE NOCASE.
	// UUID comparison is governed by UUID column collation, unaffected by NOCASE on Name.
	dbMixed, testDialectMixed := NewFakeDBOrFatal()
	defer dbMixed.Close()
	_, err = dbMixed.Exec("DROP TABLE IF EXISTS " + artifactTableName)
	require.NoError(t, err)
	_, err = dbMixed.Exec(`CREATE TABLE ` + artifactTableName + ` (
		UUID VARCHAR(255) NOT NULL PRIMARY KEY,
		Namespace VARCHAR(255),
		Name VARCHAR(255) COLLATE NOCASE,
		Type INTEGER,
		URI VARCHAR(255),
		URIHash VARCHAR(64),
		Description TEXT,
		CreatedAtInSec BIGINT,
		LastUpdateInSec BIGINT,
		Metadata TEXT,
		IdentityKey VARCHAR(255),
		NumberValue DOUBLE PRECISION
	)`)
	require.NoError(t, err)

	storeMixed := NewArtifactStore(dbMixed, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(artifactUUID1, nil), testDialectMixed)
	artMixed, err := storeMixed.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Artifact),
		URI:       strPTR("s3://bucket/test-mixed"),
		Name:      "test-artifact-mixed",
	})
	require.NoError(t, err)

	// In mixed-column table, batch containing existing lowercase ID and nonexistent uppercase ID:
	// exact match succeeds, uppercase ID does NOT match.
	mixedBatch, err := storeMixed.GetArtifactsByIDs([]string{artMixed.UUID, upperID})
	require.NoError(t, err)
	assert.Equal(t, 1, len(mixedBatch))
	assert.NotNil(t, mixedBatch[artMixed.UUID])
	assert.Nil(t, mixedBatch[upperID], "expected nonexistent uppercase ID not to resolve when only Name has NOCASE")

	// 4. Multiline SQLite column definition with COLLATE NOCASE.
	// SQLite allows newlines in column definitions, e.g. between VARCHAR(255) and COLLATE NOCASE.
	dbMultiline, testDialectMultiline := NewFakeDBOrFatal()
	defer dbMultiline.Close()
	_, err = dbMultiline.Exec("DROP TABLE IF EXISTS " + artifactTableName)
	require.NoError(t, err)
	_, err = dbMultiline.Exec(`CREATE TABLE ` + artifactTableName + ` (
		UUID VARCHAR(255)
			COLLATE NOCASE NOT NULL PRIMARY KEY,
		Namespace VARCHAR(255),
		Name VARCHAR(255),
		Type INTEGER,
		URI VARCHAR(255),
		URIHash VARCHAR(64),
		Description TEXT,
		CreatedAtInSec BIGINT,
		LastUpdateInSec BIGINT,
		Metadata TEXT,
		IdentityKey VARCHAR(255),
		NumberValue DOUBLE PRECISION
	)`)
	require.NoError(t, err)

	storeMultiline := NewArtifactStore(dbMultiline, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(artifactUUID1, nil), testDialectMultiline)
	artMultiline, err := storeMultiline.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Artifact),
		URI:       strPTR("s3://bucket/test-multiline"),
		Name:      "test-artifact-multiline",
	})
	require.NoError(t, err)

	upperMultilineID := "A23E4567-E89B-12D3-A456-426655441011"
	multilineBatch, err := storeMultiline.GetArtifactsByIDs([]string{upperMultilineID})
	require.NoError(t, err)
	assert.NotEmpty(t, multilineBatch, "expected mixed-case ID to match on multiline NOCASE column definition")
	assert.NotNil(t, multilineBatch[upperMultilineID])
	assert.Equal(t, artMultiline.UUID, multilineBatch[upperMultilineID].UUID)

	// 5. Quoted SQLite column definition with COLLATE "NOCASE".
	dbQuoted, testDialectQuoted := NewFakeDBOrFatal()
	defer dbQuoted.Close()
	_, err = dbQuoted.Exec("DROP TABLE IF EXISTS " + artifactTableName)
	require.NoError(t, err)
	_, err = dbQuoted.Exec(`CREATE TABLE ` + artifactTableName + ` (
		UUID VARCHAR(255) COLLATE "NOCASE" NOT NULL PRIMARY KEY,
		Namespace VARCHAR(255),
		Name VARCHAR(255),
		Type INTEGER,
		URI VARCHAR(255),
		URIHash VARCHAR(64),
		Description TEXT,
		CreatedAtInSec BIGINT,
		LastUpdateInSec BIGINT,
		Metadata TEXT,
		IdentityKey VARCHAR(255),
		NumberValue DOUBLE PRECISION
	)`)
	require.NoError(t, err)

	storeQuoted := NewArtifactStore(dbQuoted, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(artifactUUID1, nil), testDialectQuoted)
	artQuoted, err := storeQuoted.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Artifact),
		URI:       strPTR("s3://bucket/test-quoted"),
		Name:      "test-artifact-quoted",
	})
	require.NoError(t, err)

	upperQuotedID := "A23E4567-E89B-12D3-A456-426655441011"
	quotedBatch, err := storeQuoted.GetArtifactsByIDs([]string{upperQuotedID})
	require.NoError(t, err)
	assert.NotEmpty(t, quotedBatch, "expected mixed-case ID to match on quoted NOCASE column definition")
	assert.NotNil(t, quotedBatch[upperQuotedID])
	assert.Equal(t, artQuoted.UUID, quotedBatch[upperQuotedID].UUID)

	// 6. Collation comparison semantics (e.g. SQLite COLLATE RTRIM):
	// When table column has COLLATE RTRIM, trailing whitespace in request ID matches the stored UUID.
	// Both single-row lookup and batch lookup must succeed and return the map keyed by the requested spelling.
	dbRtrim, testDialectRtrim := NewFakeDBOrFatal()
	defer dbRtrim.Close()
	_, err = dbRtrim.Exec("DROP TABLE IF EXISTS " + artifactTableName)
	require.NoError(t, err)
	_, err = dbRtrim.Exec(`CREATE TABLE ` + artifactTableName + ` (
		UUID VARCHAR(255) COLLATE RTRIM NOT NULL PRIMARY KEY,
		Namespace VARCHAR(255),
		Name VARCHAR(255),
		Type INTEGER,
		URI VARCHAR(255),
		URIHash VARCHAR(64),
		Description TEXT,
		CreatedAtInSec BIGINT,
		LastUpdateInSec BIGINT,
		Metadata TEXT,
		IdentityKey VARCHAR(255),
		NumberValue DOUBLE PRECISION
	)`)
	require.NoError(t, err)

	storeRtrim := NewArtifactStore(dbRtrim, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(artifactUUID1, nil), testDialectRtrim)
	artRtrim, err := storeRtrim.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Artifact),
		URI:       strPTR("s3://bucket/test-rtrim"),
		Name:      "test-artifact-rtrim",
	})
	require.NoError(t, err)

	// Single lookup with trailing spaces matches under RTRIM
	var singleUUID string
	err = dbRtrim.QueryRow("SELECT UUID FROM "+artifactTableName+" WHERE UUID = ?", artRtrim.UUID+"   ").Scan(&singleUUID)
	require.NoError(t, err)
	assert.Equal(t, artRtrim.UUID, singleUUID)

	// Batch lookup with trailing spaces matches under RTRIM and keys result by requested spelling
	rtrimReqID := artRtrim.UUID + "   "
	rtrimBatch, err := storeRtrim.GetArtifactsByIDs([]string{rtrimReqID})
	require.NoError(t, err)
	assert.NotEmpty(t, rtrimBatch, "expected trailing-space ID to match under COLLATE RTRIM")
	assert.NotNil(t, rtrimBatch[rtrimReqID])
	assert.Equal(t, artRtrim.UUID, rtrimBatch[rtrimReqID].UUID)
}

func TestGetArtifactsByIDs_MoreThan500IDs(t *testing.T) {
	dbRtrim, testDialectRtrim := NewFakeDBOrFatal()
	defer dbRtrim.Close()
	_, err := dbRtrim.Exec("DROP TABLE IF EXISTS " + artifactTableName)
	require.NoError(t, err)
	_, err = dbRtrim.Exec(`CREATE TABLE ` + artifactTableName + ` (
		UUID VARCHAR(255) COLLATE RTRIM NOT NULL PRIMARY KEY,
		Namespace VARCHAR(255),
		Name VARCHAR(255),
		Type INTEGER,
		URI VARCHAR(255),
		URIHash VARCHAR(64),
		Description TEXT,
		CreatedAtInSec BIGINT,
		LastUpdateInSec BIGINT,
		Metadata TEXT,
		IdentityKey VARCHAR(255),
		NumberValue DOUBLE PRECISION
	)`)
	require.NoError(t, err)

	storeRtrim := NewArtifactStore(dbRtrim, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(artifactUUID1, nil), testDialectRtrim)
	artRtrim, err := storeRtrim.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Artifact),
		URI:       strPTR("s3://bucket/test-rtrim-501"),
		Name:      "test-artifact-rtrim-501",
	})
	require.NoError(t, err)

	// Construct at least 501 distinct IDs: 500 non-existent IDs, followed by the requested spelling past the 500th ID.
	// On SQLite, compound SELECT without batching fails at 501 terms with "too many terms in compound SELECT".
	requestedSpelling := artRtrim.UUID + "   "
	ids := make([]string, 505)
	for i := 0; i < 500; i++ {
		ids[i] = fmt.Sprintf("non-existent-artifact-%d", i)
	}
	ids[500] = requestedSpelling
	for i := 501; i < 505; i++ {
		ids[i] = fmt.Sprintf("non-existent-artifact-%d", i)
	}

	batch, err := storeRtrim.GetArtifactsByIDs(ids)
	require.NoError(t, err)
	assert.Equal(t, 1, len(batch))
	assert.NotNil(t, batch[requestedSpelling])
	assert.Equal(t, artRtrim.UUID, batch[requestedSpelling].UUID)
}

func TestGetArtifactsByURI_ExactNamespaceAndURIMatch(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	sharedURI := "s3://bucket/path/to/artifact"
	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID1, nil)
	_, err := store.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      1,
		URI:       strPTR(sharedURI),
		Name:      "match-1",
		Metadata:  map[string]interface{}{},
	})
	assert.NoError(t, err)

	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID2, nil)
	_, err = store.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      1,
		URI:       strPTR("s3://bucket/other"),
		Name:      "other-uri",
		Metadata:  map[string]interface{}{},
	})
	assert.NoError(t, err)

	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID3, nil)
	_, err = store.CreateArtifact(&model.Artifact{
		Namespace: "ns2",
		Type:      1,
		URI:       strPTR(sharedURI),
		Name:      "other-ns",
		Metadata:  map[string]interface{}{},
	})
	assert.NoError(t, err)

	matched, err := store.GetArtifactsByURI("ns1", sharedURI)
	assert.NoError(t, err)
	assert.Len(t, matched, 1)
	assert.Equal(t, "match-1", matched[0].Name)
	assert.Equal(t, "ns1", matched[0].Namespace)
	assert.Equal(t, sharedURI, *matched[0].URI)
	assert.Equal(t, artifactURIHash(sharedURI), matched[0].URIHash)
}

func TestGetArtifactsByURI_EmptyNamespaceSingleUser(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	sharedURI := "s3://bucket/path/to/artifact"
	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID1, nil)
	_, err := store.CreateArtifact(&model.Artifact{
		Namespace: "",
		Type:      1,
		URI:       strPTR(sharedURI),
		Name:      "single-user-match",
		Metadata:  map[string]interface{}{},
	})
	assert.NoError(t, err)

	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID2, nil)
	_, err = store.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      1,
		URI:       strPTR(sharedURI),
		Name:      "namespaced-same-uri",
		Metadata:  map[string]interface{}{},
	})
	assert.NoError(t, err)

	matched, err := store.GetArtifactsByURI("", sharedURI)
	assert.NoError(t, err)
	assert.Len(t, matched, 1)
	assert.Equal(t, "single-user-match", matched[0].Name)
	assert.Equal(t, "", matched[0].Namespace)
	assert.Equal(t, sharedURI, *matched[0].URI)
}

func TestGetArtifactsByURI_FiltersHashCollisions(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	lookupURI := "s3://bucket/path/to/artifact"
	lookupHash := artifactURIHash(lookupURI)

	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID1, nil)
	_, err := store.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      1,
		URI:       strPTR(lookupURI),
		Name:      "real-match",
		Metadata:  map[string]interface{}{},
	})
	assert.NoError(t, err)

	// Simulate a hash collision: same URIHash, different URI.
	_, err = db.Exec(
		`INSERT INTO artifacts (UUID, Namespace, Type, URI, URIHash, Name, Description, CreatedAtInSec, LastUpdateInSec, Metadata, NumberValue)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		artifactUUID2,
		"ns1",
		1,
		"s3://bucket/different-uri",
		lookupHash,
		"collision",
		"",
		1,
		1,
		"{}",
		nil,
	)
	require.NoError(t, err)

	matched, err := store.GetArtifactsByURI("ns1", lookupURI)
	assert.NoError(t, err)
	assert.Len(t, matched, 1)
	assert.Equal(t, "real-match", matched[0].Name)
	assert.Equal(t, lookupURI, *matched[0].URI)
}

func TestArtifactURIHash_EmptyURI(t *testing.T) {
	assert.Equal(t, "", artifactURIHash(""))
}

func TestListArtifacts_BasicFiltersAndPagination(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	// Seed 3 artifacts across 2 namespaces and types
	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID1, nil)
	_, err := store.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      1,
		URI:       strPTR("u1"),
		Name:      "a1",
		Metadata:  map[string]interface{}{"m": 1},
	})
	assert.NoError(t, err)

	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID2, nil)
	_, err = store.CreateArtifact(&model.Artifact{
		Namespace: "ns1",
		Type:      2,
		URI:       strPTR("u2"),
		Name:      "a2",
		Metadata:  map[string]interface{}{"m": 2},
	})
	assert.NoError(t, err)

	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID3, nil)
	_, err = store.CreateArtifact(&model.Artifact{
		Namespace: "ns2",
		Type:      1,
		URI:       strPTR("u3"),
		Name:      "a3",
		Metadata:  map[string]interface{}{"m": 3},
	})
	assert.NoError(t, err)

	// List all
	opts, _ := list.NewOptions(&model.Artifact{}, 10, "", nil)
	all, total, npt, err := store.ListArtifacts(&model.FilterContext{}, opts)
	assert.NoError(t, err)
	assert.Equal(t, 3, len(all))
	assert.Equal(t, 3, total)
	assert.Equal(t, "", npt)

	// Filter by Namespace
	opts2, _ := list.NewOptions(&model.Artifact{}, 10, "", nil)
	nsFiltered, total2, _, err := store.ListArtifacts(&model.FilterContext{ReferenceKey: &model.ReferenceKey{Type: model.NamespaceResourceType, ID: "ns1"}}, opts2)
	assert.NoError(t, err)
	assert.Equal(t, 2, len(nsFiltered))
	assert.Equal(t, 2, total2)

	// Filter predicate on Type equals 1
	fProto := &apiv2.Filter{Predicates: []*apiv2.Predicate{
		{Key: "type", Operation: apiv2.Predicate_EQUALS, Value: &apiv2.Predicate_IntValue{IntValue: 1}},
	}}
	f, err := filter.New(fProto)
	assert.NoError(t, err)
	opts3, err := list.NewOptions(&model.Artifact{}, 10, "", f)
	assert.NoError(t, err)
	filtered, total3, _, err := store.ListArtifacts(&model.FilterContext{}, opts3)
	assert.NoError(t, err)
	assert.Equal(t, 2, len(filtered))
	assert.Equal(t, 2, total3)

	// Pagination page size 2 with token
	opts4, _ := list.NewOptions(&model.Artifact{}, 2, "", nil)
	page1, total4, token, err := store.ListArtifacts(&model.FilterContext{}, opts4)
	assert.NoError(t, err)
	assert.Equal(t, 2, len(page1))
	assert.Equal(t, 3, total4)
	assert.NotEqual(t, "", token)

	opts5, err := list.NewOptionsFromToken(token, 2)
	assert.NoError(t, err)
	page2, total5, token2, err := store.ListArtifacts(&model.FilterContext{}, opts5)
	assert.NoError(t, err)
	assert.Equal(t, 1, len(page2))
	assert.Equal(t, 3, total5)
	assert.Equal(t, "", token2)
}

func TestCreateArtifactWithTask_RollsBackArtifactOnLinkFailure(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	store.createArtifactTaskInTransaction = func(tx *sql.Tx, artifactTask *model.ArtifactTask) (*model.ArtifactTask, error) {
		return nil, errors.New("injected artifact-task failure")
	}

	_, _, err := store.CreateArtifactWithTask(
		&model.Artifact{
			Namespace: "ns1",
			Type:      model.ArtifactType(apiv2.Artifact_Model),
			Name:      "should-rollback",
		},
		&model.ArtifactTask{
			TaskID:      "task-id",
			RunUUID:     "run-id",
			Type:        model.IOType(apiv2.IOType_OUTPUT),
			ArtifactKey: "output",
			Producer: model.JSONData{
				"taskName": "task-name",
			},
		},
		"",
	)
	require.Error(t, err)

	var artifactCount, linkCount, identityCount int

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifacts").Scan(&artifactCount),
	)

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifact_tasks").Scan(&linkCount),
	)

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifact_write_identities").Scan(&identityCount),
	)

	assert.Equal(t, 0, artifactCount)
	assert.Equal(t, 0, linkCount)
	assert.Equal(t, 0, identityCount)
}

func TestCreateArtifactWithTask_RollsBackOnIdentityFailure(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	store.createArtifactWriteIdentity = func(*sql.Tx, *model.ArtifactWriteIdentity) error {
		return errors.New("injected artifact-write-identity failure")
	}

	_, _, err := store.CreateArtifactWithTask(
		&model.Artifact{
			Namespace: "ns1",
			Type:      model.ArtifactType(apiv2.Artifact_Model),
			Name:      "should-rollback",
		},
		&model.ArtifactTask{
			TaskID:      "task-id",
			RunUUID:     "run-id",
			Type:        model.IOType(apiv2.IOType_OUTPUT),
			ArtifactKey: "output",
			Producer: model.JSONData{
				"taskName": "task-name",
			},
		},
		"operation-identity-failure",
	)
	require.Error(t, err)

	var artifactCount, linkCount, identityCount int

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifacts").Scan(&artifactCount),
	)

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifact_tasks").Scan(&linkCount),
	)

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifact_write_identities").Scan(&identityCount),
	)

	assert.Equal(t, 0, artifactCount)
	assert.Equal(t, 0, linkCount)
	assert.Equal(t, 0, identityCount)
}

func artifactBatchRows(count int) ([]*model.Artifact, []*model.ArtifactTask, []string) {
	artifacts := make([]*model.Artifact, count)
	links := make([]*model.ArtifactTask, count)
	for i := range count {
		artifacts[i] = &model.Artifact{
			Namespace: "ns1", Type: model.ArtifactType(apiv2.Artifact_Model), Name: fmt.Sprintf("model-%d", i),
		}
		links[i] = &model.ArtifactTask{
			TaskID: taskID1, RunUUID: runID1, Type: model.IOType(apiv2.IOType_ITERATOR_OUTPUT),
			ArtifactKey: "model", Producer: model.JSONData{"taskName": "task", "iteration": i},
		}
	}
	return artifacts, links, make([]string, count)
}

func TestBulkArtifactInsertWork(t *testing.T) {
	db, store, tasks, _, linkStore := initializeArtifactTaskDeps()
	defer db.Close()
	store.uuid, linkStore.uuid = util.NewUUIDGenerator(), util.NewUUIDGenerator()
	_, err := tasks.CreateTask(&model.Task{RunUUID: runID1, Name: "task", Namespace: "ns1"})
	require.NoError(t, err)

	// SQLite authorizes each INSERT statement once, regardless of its row count.
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	inserts := make(map[string]int)
	err = conn.Raw(func(driverConn any) error {
		driverConn.(*sqlite3.SQLiteConn).RegisterAuthorizer(func(op int, table, _, _ string) int {
			if op == sqlite3.SQLITE_INSERT {
				inserts[table]++
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	const count = 1001
	artifacts, links, operations := artifactBatchRows(count)
	created, outputs, err := store.CreateArtifactsWithTasks(artifacts, links, operations)
	require.NoError(t, err)
	require.Len(t, created, count)
	require.Len(t, outputs, count)
	t.Logf("%d outputs used %d artifact and %d link INSERTs", count, inserts[artifactTableName], inserts[artifactTaskTableName])
	for _, table := range []string{artifactTableName, artifactTaskTableName} {
		assert.Positive(t, inserts[table])
		assert.Less(t, inserts[table], count/10)
	}
	clear(inserts)
	for i, output := range outputs {
		require.Equal(t, created[i].UUID, output.ArtifactID)
		require.Equal(t, int64(i), output.Iteration)
		require.Empty(t, links[i].ArtifactID)
		links[i].ArtifactID = created[i].UUID
		links[i].Type = model.IOType(apiv2.IOType_COMPONENT_INPUT)
	}
	inputs, err := linkStore.CreateArtifactTasks(links)
	require.NoError(t, err)
	require.Len(t, inputs, count)
	t.Logf("%d input links used %d INSERTs", count, inserts[artifactTaskTableName])
	assert.Positive(t, inserts[artifactTaskTableName])
	assert.Less(t, inserts[artifactTaskTableName], count/10)
	for _, i := range []int{0, count / 2, count - 1} {
		stored, err := linkStore.GetArtifactTask(inputs[i].UUID)
		require.NoError(t, err)
		require.Equal(t, created[i].UUID, stored.ArtifactID)
		require.Equal(t, int64(i), stored.Iteration)
	}

	// A large payload flushes the block. A row larger than the target
	// still succeeds in a statement of its own.
	clear(inserts)
	artifacts, links, operations = artifactBatchRows(3)
	artifacts[1].Metadata = model.JSONData{"note": strings.Repeat("x", maxArtifactInsertBytes+1)}
	_, _, err = store.CreateArtifactsWithTasks(artifacts, links, operations)
	require.NoError(t, err)
	require.Equal(t, 3, inserts[artifactTableName])
}

func TestCreateArtifactsWithTasks_RollsBackWholeBatchOnFailure(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()
	store.uuid = util.NewUUIDGenerator()

	// Fail the final link after earlier INSERTs and an identity claim.
	_, err := db.Exec(`CREATE TRIGGER fail_last_link BEFORE INSERT ON artifact_tasks
		WHEN NEW.ArtifactKey = 'reject' BEGIN SELECT RAISE(ABORT, 'late link failure'); END`)
	require.NoError(t, err)
	outputs, links, operations := artifactBatchRows(maxArtifactInsertRows + 2)
	operations[0] = "publish"
	links[len(links)-1].ArtifactKey = "reject"
	_, _, err = store.CreateArtifactsWithTasks(outputs, links, operations)
	require.ErrorContains(t, err, "late link failure")
	artifacts, linkCount, identities := countArtifactReplayRows(t, db)
	require.Equal(t, []int{0, 0, 0}, []int{artifacts, linkCount, identities})
}

func TestBulkArtifactReplayAndRollbackAcrossStatements(t *testing.T) {
	for _, driver := range []string{"sqlite", "mysql", "pgx"} {
		t.Run(driver, func(t *testing.T) {
			var dbs []*sql.DB
			var d dialect.DBDialect
			if driver == "sqlite" {
				db, testDialect := NewFakeDBOrFatal()
				defer db.Close()
				dbs, d = []*sql.DB{db}, testDialect
			} else {
				dbs, d = recurringIntegrationDatabases(t, driver)
			}
			f := newProductionWriteFixture(t, dbs, d, "bulk-run")
			artifacts, links, operations := artifactBatchRows(maxArtifactInsertRows + 3)
			for i := range links {
				links[i].TaskID, links[i].RunUUID = f.task.UUID, f.runID
				artifacts[i].Namespace = f.task.Namespace
				artifacts[i].Metadata = model.JSONData{"key": "value"}
			}
			last := len(links) - 1
			operations[0], operations[last] = "publish", "publish"
			artifacts[last], links[last] = artifacts[0], links[0]
			created, outputs, err := f.store(0).CreateArtifactsWithTasks(artifacts, links, operations)
			require.NoError(t, err)
			require.Equal(t, created[0].UUID, created[last].UUID)
			require.Equal(t, outputs[0].UUID, outputs[last].UUID)

			artifacts[last] = f.artifact("conflicting-replay")
			_, _, err = f.store(0).CreateArtifactsWithTasks(artifacts, links, operations)
			requireUserErrorCode(t, err, codes.InvalidArgument)

			// A duplicate in the final link statement must undo all earlier inserts.
			inputs := make([]*model.ArtifactTask, len(links))
			for i := range inputs {
				inputs[i] = f.link(fmt.Sprintf("input-%d", i))
				inputs[i].ArtifactID = created[0].UUID
				inputs[i].Type = model.IOType(apiv2.IOType_COMPONENT_INPUT)
			}
			inputs[last] = inputs[0]
			store := NewArtifactTaskStore(dbs[0], util.NewUUIDGenerator(), d)
			_, err = store.CreateArtifactTasks(inputs)
			require.Error(t, err)
			artifactCount, linkCount, identities := countArtifactReplayRows(t, dbs[0])
			require.Equal(t, []int{last, last, 1}, []int{artifactCount, linkCount, identities})
		})
	}
}

func TestFindOrCreateArtifactWithTask_ConcurrentReuseCreatesOneArtifact(t *testing.T) {
	db, testDialect := NewFakeDBOrFatal()
	defer db.Close()
	db.SetMaxOpenConns(1)

	firstStore := NewArtifactStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(artifactUUID1, nil), testDialect)
	secondStore := NewArtifactStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(artifactUUID2, nil), testDialect)
	stores := []*ArtifactStore{firstStore, secondStore}

	sharedURI := "s3://bucket/shared-model"
	start := make(chan struct{})
	results := make(chan *model.Artifact, len(stores))
	errors := make(chan error, len(stores))
	var waitGroup sync.WaitGroup
	for index, store := range stores {
		waitGroup.Add(1)
		go func(taskStore *ArtifactStore, taskIndex int) {
			defer waitGroup.Done()
			<-start
			createdArtifact, _, err := taskStore.FindOrCreateArtifactWithTask(
				&model.Artifact{
					Namespace: "ns1",
					Type:      model.ArtifactType(apiv2.Artifact_Model),
					URI:       strPTR(sharedURI),
					Name:      "shared-model",
					Metadata:  model.JSONData{"source": "importer"},
				},
				&model.ArtifactTask{
					TaskID:      fmt.Sprintf("task-%d", taskIndex),
					RunUUID:     fmt.Sprintf("run-%d", taskIndex),
					Type:        model.IOType(apiv2.IOType_OUTPUT),
					ArtifactKey: "artifact",
					Producer: model.JSONData{
						"taskName": fmt.Sprintf("importer-%d", taskIndex),
					},
				},
			)
			results <- createdArtifact
			errors <- err
		}(store, index)
	}
	close(start)
	waitGroup.Wait()
	close(results)
	close(errors)

	for err := range errors {
		require.NoError(t, err)
	}
	var artifactID string
	for createdArtifact := range results {
		require.NotNil(t, createdArtifact)
		if artifactID == "" {
			artifactID = createdArtifact.UUID
		} else {
			assert.Equal(t, artifactID, createdArtifact.UUID)
		}
	}

	var artifactCount int
	row := db.QueryRow("SELECT count(*) FROM artifacts")
	require.NoError(t, row.Scan(&artifactCount))
	assert.Equal(t, 1, artifactCount)

	var linkCount int
	row = db.QueryRow("SELECT count(*) FROM artifact_tasks")
	require.NoError(t, row.Scan(&linkCount))
	assert.Equal(t, 2, linkCount)
}

func TestFindOrCreateArtifactWithTask_UnconditionalCreateAllowsDuplicates(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	sharedURI := "s3://bucket/shared-model"
	first, _, err := store.CreateArtifactWithTask(
		&model.Artifact{
			Namespace: "ns1",
			Type:      model.ArtifactType(apiv2.Artifact_Model),
			URI:       strPTR(sharedURI),
			Name:      "shared-model",
		},
		&model.ArtifactTask{
			TaskID:      "task-1",
			RunUUID:     "run-1",
			Type:        model.IOType(apiv2.IOType_OUTPUT),
			ArtifactKey: "artifact",
			Producer:    model.JSONData{"taskName": "importer-1"},
		},
		"",
	)
	require.NoError(t, err)

	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID2, nil)
	second, _, err := store.CreateArtifactWithTask(
		&model.Artifact{
			Namespace: "ns1",
			Type:      model.ArtifactType(apiv2.Artifact_Model),
			URI:       strPTR(sharedURI),
			Name:      "shared-model",
		},
		&model.ArtifactTask{
			TaskID:      "task-2",
			RunUUID:     "run-2",
			Type:        model.IOType(apiv2.IOType_OUTPUT),
			ArtifactKey: "artifact",
			Producer:    model.JSONData{"taskName": "importer-2"},
		},
		"",
	)
	require.NoError(t, err)
	assert.NotEqual(t, first.UUID, second.UUID)

	var artifactCount int
	row := db.QueryRow("SELECT count(*) FROM artifacts")
	require.NoError(t, row.Scan(&artifactCount))
	assert.Equal(t, 2, artifactCount)
}

func TestFindOrCreateArtifactWithTask_ReplaysSameTaskLinkIdempotently(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	sharedURI := "s3://bucket/shared-model"
	artifact := &model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Model),
		URI:       strPTR(sharedURI),
		Name:      "shared-model",
		Metadata:  model.JSONData{"source": "importer"},
	}
	link := &model.ArtifactTask{
		TaskID:      "task-1",
		RunUUID:     "run-1",
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		ArtifactKey: "artifact",
		Producer:    model.JSONData{"taskName": "importer"},
	}

	firstArtifact, firstLink, err := store.FindOrCreateArtifactWithTask(artifact, link)
	require.NoError(t, err)

	secondArtifact, secondLink, err := store.FindOrCreateArtifactWithTask(artifact, link)
	require.NoError(t, err)
	assert.Equal(t, firstArtifact.UUID, secondArtifact.UUID)
	assert.Equal(t, firstLink.UUID, secondLink.UUID)

	var linkCount int
	row := db.QueryRow("SELECT count(*) FROM artifact_tasks")
	require.NoError(t, row.Scan(&linkCount))
	assert.Equal(t, 1, linkCount)
}

func TestFindOrCreateArtifactWithTask_RecoversAfterIdentityKeyConflict(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	sharedURI := "s3://bucket/shared-model"
	artifact := &model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Model),
		URI:       strPTR(sharedURI),
		Name:      "shared-model",
		Metadata:  model.JSONData{"source": "importer"},
	}
	identityKey, err := computeArtifactIdentityKey(artifact)
	require.NoError(t, err)
	artifact.IdentityKey = &identityKey

	existing, _, err := store.CreateArtifactWithTask(
		artifact,
		&model.ArtifactTask{
			TaskID:      "task-1",
			RunUUID:     "run-1",
			Type:        model.IOType(apiv2.IOType_OUTPUT),
			ArtifactKey: "artifact",
			Producer:    model.JSONData{"taskName": "importer-1"},
		},
		"",
	)
	require.NoError(t, err)

	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID2, nil)
	reused, reusedLink, err := store.FindOrCreateArtifactWithTask(
		&model.Artifact{
			Namespace: "ns1",
			Type:      model.ArtifactType(apiv2.Artifact_Model),
			URI:       strPTR(sharedURI),
			Name:      "shared-model",
			Metadata:  model.JSONData{"source": "importer"},
		},
		&model.ArtifactTask{
			TaskID:      "task-2",
			RunUUID:     "run-2",
			Type:        model.IOType(apiv2.IOType_OUTPUT),
			ArtifactKey: "artifact",
			Producer:    model.JSONData{"taskName": "importer-2"},
		},
	)
	require.NoError(t, err)
	assert.Equal(t, existing.UUID, reused.UUID, "reused artifact should have the same UUID as the existing artifact")
	assert.Equal(t, existing.UUID, reusedLink.ArtifactID, "reused link should have the same artifact ID as the existing artifact")

	var artifactCount int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM artifacts").Scan(&artifactCount))
	assert.Equal(t, 1, artifactCount, "reuse must not insert a second artifact row")
}

func TestComputeArtifactWritePayloadHash(t *testing.T) {
	uri := "s3://bucket/output"

	artifact := &model.Artifact{
		Type:        model.ArtifactType(apiv2.Artifact_Model),
		URI:         &uri,
		Name:        "model",
		Description: "trained model",
		Metadata: model.JSONData{
			"z": "last",
			"a": "first",
		},
	}

	artifactTask := &model.ArtifactTask{
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		Iteration:   model.ArtifactTaskNoIteration,
		ArtifactKey: "output",
		Producer:    model.JSONData{"taskName": "train"},
	}

	first, err := computeArtifactWritePayloadHash(artifact, artifactTask)
	require.NoError(t, err)

	reordered := &model.Artifact{
		Type:        artifact.Type,
		URI:         artifact.URI,
		Name:        artifact.Name,
		Description: artifact.Description,
		Metadata: model.JSONData{
			"a": "first",
			"z": "last",
		},
	}

	second, err := computeArtifactWritePayloadHash(reordered, artifactTask)
	require.NoError(t, err)

	assert.Equal(t, first, second)
}

func TestComputeArtifactWritePayloadHash_ChangesWithPayload(t *testing.T) {
	uri := "s3://bucket/output"

	artifact := &model.Artifact{
		Type: model.ArtifactType(apiv2.Artifact_Model),
		URI:  &uri,
		Name: "model",
	}

	artifactTask := &model.ArtifactTask{
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		Iteration:   model.ArtifactTaskNoIteration,
		ArtifactKey: "output",
		Producer:    model.JSONData{"taskName": "train"},
	}

	first, err := computeArtifactWritePayloadHash(artifact, artifactTask)
	require.NoError(t, err)

	artifact.Name = "different-model"

	second, err := computeArtifactWritePayloadHash(artifact, artifactTask)
	require.NoError(t, err)

	assert.NotEqual(t, first, second)

	firstLink := *artifactTask
	firstLink.ArtifactKey = "output-a"

	secondLink := *artifactTask
	secondLink.ArtifactKey = "output-b"

	firstLinkHash, err := computeArtifactWritePayloadHash(artifact, &firstLink)
	require.NoError(t, err)

	secondLinkHash, err := computeArtifactWritePayloadHash(artifact, &secondLink)
	require.NoError(t, err)

	assert.NotEqual(t, firstLinkHash, secondLinkHash)

	firstLink = *artifactTask
	firstLink.Iteration = 0

	secondLink = *artifactTask
	secondLink.Iteration = 1

	firstIterationHash, err := computeArtifactWritePayloadHash(artifact, &firstLink)
	require.NoError(t, err)

	secondIterationHash, err := computeArtifactWritePayloadHash(artifact, &secondLink)
	require.NoError(t, err)

	assert.NotEqual(t, firstIterationHash, secondIterationHash)
}

func TestComputeArtifactWritePayloadHash_NumberValuePresenceMatters(t *testing.T) {
	withoutValue := &model.Artifact{
		Type: model.ArtifactType(apiv2.Artifact_Model),
	}

	zero := float64(0)
	withZero := &model.Artifact{
		Type:        model.ArtifactType(apiv2.Artifact_Model),
		NumberValue: &zero,
	}

	artifactTask := &model.ArtifactTask{
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		Iteration:   model.ArtifactTaskNoIteration,
		ArtifactKey: "output",
		Producer:    model.JSONData{"taskName": "train"},
	}

	first, err := computeArtifactWritePayloadHash(withoutValue, artifactTask)
	require.NoError(t, err)

	second, err := computeArtifactWritePayloadHash(withZero, artifactTask)
	require.NoError(t, err)

	assert.NotEqual(t, first, second)
}

func TestCreateArtifactWithTask_ReplayOfCommittedWriteDoesNotDuplicate(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	newArtifact := func() *model.Artifact {
		return &model.Artifact{
			Namespace: "ns1",
			Type:      model.ArtifactType(apiv2.Artifact_Model),
			URI:       strPTR("s3://bucket/output-model"),
			Name:      "output-model",
		}
	}
	newLink := func() *model.ArtifactTask {
		return &model.ArtifactTask{
			TaskID:      "task-1",
			RunUUID:     "run-1",
			Type:        model.IOType(apiv2.IOType_OUTPUT),
			ArtifactKey: "output",
			Producer:    model.JSONData{"taskName": "train"},
		}
	}

	first, firstLink, err := store.CreateArtifactWithTask(
		newArtifact(),
		newLink(),
		"operation-replay-1",
	)
	require.NoError(t, err)

	// Simulate a lost response: the caller retries the same request.
	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID2, nil)

	second, secondLink, err := store.CreateArtifactWithTask(
		newArtifact(),
		newLink(),
		"operation-replay-1",
	)
	require.NoError(t, err)

	assert.Equal(t, first.UUID, second.UUID, "replay should return the original artifact")
	assert.Equal(t, firstLink.UUID, secondLink.UUID, "replay should return the original link")

	var artifactCount, linkCount int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM artifacts").Scan(&artifactCount))
	require.NoError(t, db.QueryRow("SELECT count(*) FROM artifact_tasks").Scan(&linkCount))
	assert.Equal(t, 1, artifactCount)
	assert.Equal(t, 1, linkCount)
}

func TestCreateArtifactWithTask_ConcurrentSameIdentityConverges(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "artifact-store.db")

	gormDB, err := gorm.Open(
		sqlite.Open("file:"+dbPath+"?_busy_timeout=5000&_journal_mode=WAL&_txlock=immediate"),
		&gorm.Config{},
	)
	require.NoError(t, err)

	require.NoError(t, gormDB.AutoMigrate(model.AllModels()...))

	db, err := gormDB.DB()
	require.NoError(t, err)
	defer db.Close()

	db.SetMaxOpenConns(4)

	testDialect := dialect.NewDBDialect("sqlite")
	firstStore := NewArtifactStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(artifactUUID1, nil),
		testDialect,
	)
	secondStore := NewArtifactStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(artifactUUID2, nil),
		testDialect,
	)

	artifact := &model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Model),
		Name:      "concurrent-write",
	}

	artifactTask := &model.ArtifactTask{
		TaskID:      "task-id",
		RunUUID:     "run-id",
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		ArtifactKey: "output",
		Producer: model.JSONData{
			"taskName": "task-name",
		},
	}

	type result struct {
		artifact     *model.Artifact
		artifactTask *model.ArtifactTask
		err          error
	}

	start := make(chan struct{})
	results := make(chan result, 2)

	var waitGroup sync.WaitGroup
	for _, store := range []*ArtifactStore{firstStore, secondStore} {
		waitGroup.Add(1)

		go func(store *ArtifactStore) {
			defer waitGroup.Done()

			<-start

			createdArtifact, createdArtifactTask, err :=
				store.CreateArtifactWithTask(
					artifact,
					artifactTask,
					"operation-concurrent-1",
				)

			results <- result{
				artifact:     createdArtifact,
				artifactTask: createdArtifactTask,
				err:          err,
			}
		}(store)
	}

	close(start)
	waitGroup.Wait()
	close(results)

	var resultsList []result
	for result := range results {
		resultsList = append(resultsList, result)
	}

	require.Len(t, resultsList, 2)

	for _, result := range resultsList {
		require.NoError(t, result.err)
		require.NotNil(t, result.artifact)
		require.NotNil(t, result.artifactTask)
	}

	assert.Equal(t, resultsList[0].artifact.UUID, resultsList[1].artifact.UUID)
	assert.Equal(t, resultsList[0].artifactTask.UUID, resultsList[1].artifactTask.UUID)

	var artifactCount, linkCount, identityCount int

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifacts").Scan(&artifactCount),
	)
	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifact_tasks").Scan(&linkCount),
	)
	require.NoError(
		t,
		db.QueryRow(
			"SELECT count(*) FROM artifact_write_identities",
		).Scan(&identityCount),
	)

	assert.Equal(t, 1, artifactCount)
	assert.Equal(t, 1, linkCount)
	assert.Equal(t, 1, identityCount)
}

func TestCreateArtifactWithTask_ConcurrentSameIdentityDifferentPayloadConflicts(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "artifact-store.db")

	gormDB, err := gorm.Open(
		sqlite.Open("file:"+dbPath+"?_busy_timeout=5000&_journal_mode=WAL&_txlock=immediate"),
		&gorm.Config{},
	)
	require.NoError(t, err)

	require.NoError(t, gormDB.AutoMigrate(model.AllModels()...))

	db, err := gormDB.DB()
	require.NoError(t, err)
	defer db.Close()

	db.SetMaxOpenConns(4)

	testDialect := dialect.NewDBDialect("sqlite")
	firstStore := NewArtifactStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(artifactUUID1, nil),
		testDialect,
	)
	secondStore := NewArtifactStore(
		db,
		util.NewFakeTimeForEpoch(),
		util.NewFakeUUIDGeneratorOrFatal(artifactUUID2, nil),
		testDialect,
	)

	artifactA := &model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Model),
		Name:      "model-a",
		Metadata:  model.JSONData{"key": "value-a"},
	}

	artifactB := &model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Model),
		Name:      "model-b",
		Metadata:  model.JSONData{"key": "value-b"},
	}

	taskA := &model.ArtifactTask{
		TaskID:      "task-1",
		RunUUID:     "run-1",
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		ArtifactKey: "output",
		Producer:    model.JSONData{"taskName": "train"},
	}

	taskB := *taskA

	const operationID = "operation-concurrent-conflict-1"

	start := make(chan struct{})
	results := make(chan error, 2)

	var waitGroup sync.WaitGroup
	waitGroup.Add(2)

	go func() {
		defer waitGroup.Done()

		<-start

		_, _, err := firstStore.CreateArtifactWithTask(
			artifactA,
			taskA,
			operationID,
		)

		results <- err
	}()

	go func() {
		defer waitGroup.Done()

		<-start

		_, _, err := secondStore.CreateArtifactWithTask(
			artifactB,
			&taskB,
			operationID,
		)

		results <- err
	}()

	close(start)
	waitGroup.Wait()
	close(results)

	var resultErrors []error
	for err := range results {
		resultErrors = append(resultErrors, err)
	}

	require.Len(t, resultErrors, 2)

	require.True(
		t,
		(resultErrors[0] == nil && resultErrors[1] != nil) ||
			(resultErrors[0] != nil && resultErrors[1] == nil),
		"expected exactly one success and one conflict: %v",
		resultErrors,
	)

	var conflictErr error
	for _, err := range resultErrors {
		if err != nil {
			conflictErr = err
			break
		}
	}

	require.Error(t, conflictErr)
	assert.Contains(
		t,
		conflictErr.Error(),
		"already exists with a different payload",
	)

	var artifactCount, linkCount, identityCount int

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifacts").Scan(&artifactCount),
	)
	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifact_tasks").Scan(&linkCount),
	)
	require.NoError(
		t,
		db.QueryRow(
			"SELECT count(*) FROM artifact_write_identities",
		).Scan(&identityCount),
	)

	assert.Equal(t, 1, artifactCount)
	assert.Equal(t, 1, linkCount)
	assert.Equal(t, 1, identityCount)
}

func TestCreateArtifactWithTask_ReplayWithDifferentPayloadReturnsConflict(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	firstArtifact := &model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Model),
		URI:       strPTR("s3://bucket/output-model"),
		Name:      "output-model",
	}

	firstLink := &model.ArtifactTask{
		TaskID:      "task-1",
		RunUUID:     "run-1",
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		ArtifactKey: "output",
		Producer:    model.JSONData{"taskName": "train"},
	}

	first, _, err := store.CreateArtifactWithTask(
		firstArtifact,
		firstLink,
		"operation-conflict-1",
	)
	require.NoError(t, err)

	secondArtifact := &model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Model),
		URI:       strPTR("s3://bucket/output-model"),
		Name:      "different-output-model",
	}

	secondLink := &model.ArtifactTask{
		TaskID:      "task-1",
		RunUUID:     "run-1",
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		ArtifactKey: "output",
		Producer:    model.JSONData{"taskName": "train"},
	}

	_, _, err = store.CreateArtifactWithTask(
		secondArtifact,
		secondLink,
		"operation-conflict-1",
	)
	require.Error(t, err)

	assert.Contains(t, err.Error(), "already exists with a different payload")
	requireUserErrorCode(t, err, codes.InvalidArgument)

	var artifactCount, linkCount, identityCount int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM artifacts").Scan(&artifactCount))
	require.NoError(t, db.QueryRow("SELECT count(*) FROM artifact_tasks").Scan(&linkCount))
	require.NoError(t, db.QueryRow("SELECT count(*) FROM artifact_write_identities").Scan(&identityCount))

	assert.Equal(t, 1, artifactCount)
	assert.Equal(t, 1, linkCount)
	assert.Equal(t, 1, identityCount)
	assert.NotEmpty(t, first.UUID)
}

func TestCreateArtifactWithTask_DifferentOperationIDsCreateDistinctWrite(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	newArtifact := func() *model.Artifact {
		return &model.Artifact{
			Namespace: "ns1",
			Type:      model.ArtifactType(apiv2.Artifact_Model),
			URI:       strPTR("s3://bucket/output-model"),
			Name:      "output-model",
		}
	}

	newLink := func() *model.ArtifactTask {
		return &model.ArtifactTask{
			TaskID:      "task-1",
			RunUUID:     "run-1",
			Type:        model.IOType(apiv2.IOType_OUTPUT),
			ArtifactKey: "output",
			Producer:    model.JSONData{"taskName": "train"},
		}
	}

	first, firstLink, err := store.CreateArtifactWithTask(
		newArtifact(),
		newLink(),
		"operation-1",
	)
	require.NoError(t, err)

	// Use a different generated UUID for the second physical artifact.
	// Different operation IDs represent distinct logical writes.
	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID2, nil)

	second, secondLink, err := store.CreateArtifactWithTask(
		newArtifact(),
		newLink(),
		"operation-2",
	)
	require.NoError(t, err)

	assert.NotEqual(t, first.UUID, second.UUID)
	assert.NotEqual(t, firstLink.UUID, secondLink.UUID)

	var artifactCount, linkCount, identityCount int

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifacts").Scan(&artifactCount),
	)

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifact_tasks").Scan(&linkCount),
	)

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifact_write_identities").Scan(&identityCount),
	)

	assert.Equal(t, 2, artifactCount)
	assert.Equal(t, 2, linkCount)
	assert.Equal(t, 2, identityCount)
}

func TestCreateArtifactWithTask_DifferentTaskIDCreatesDistinctWrite(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	newArtifact := func() *model.Artifact {
		return &model.Artifact{
			Namespace: "ns1",
			Type:      model.ArtifactType(apiv2.Artifact_Model),
			URI:       strPTR("s3://bucket/output-model"),
			Name:      "output-model",
		}
	}

	firstLink := &model.ArtifactTask{
		TaskID:      "task-1",
		RunUUID:     "run-1",
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		ArtifactKey: "output",
		Producer:    model.JSONData{"taskName": "train"},
	}

	secondLink := &model.ArtifactTask{
		TaskID:      "task-2",
		RunUUID:     "run-1",
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		ArtifactKey: "output",
		Producer:    model.JSONData{"taskName": "train"},
	}

	first, firstArtifactTask, err := store.CreateArtifactWithTask(
		newArtifact(),
		firstLink,
		"operation-task-scope-1",
	)
	require.NoError(t, err)

	// Use a different generated UUID for the second physical artifact.
	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID2, nil)

	second, secondArtifactTask, err := store.CreateArtifactWithTask(
		newArtifact(),
		secondLink,
		"operation-task-scope-1",
	)
	require.NoError(t, err)

	assert.NotEqual(t, first.UUID, second.UUID)
	assert.NotEqual(t, firstArtifactTask.UUID, secondArtifactTask.UUID)

	var artifactCount, linkCount, identityCount int

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifacts").Scan(&artifactCount),
	)

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifact_tasks").Scan(&linkCount),
	)

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifact_write_identities").Scan(&identityCount),
	)

	assert.Equal(t, 2, artifactCount)
	assert.Equal(t, 2, linkCount)
	assert.Equal(t, 2, identityCount)
}

func TestCreateArtifactWithTask_DifferentRunUUIDCreatesDistinctWrite(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	newArtifact := func() *model.Artifact {
		return &model.Artifact{
			Namespace: "ns1",
			Type:      model.ArtifactType(apiv2.Artifact_Model),
			URI:       strPTR("s3://bucket/output-model"),
			Name:      "output-model",
		}
	}

	firstLink := &model.ArtifactTask{
		TaskID:      "task-1",
		RunUUID:     "run-1",
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		ArtifactKey: "output",
		Producer:    model.JSONData{"taskName": "train"},
	}

	secondLink := &model.ArtifactTask{
		TaskID:      "task-1",
		RunUUID:     "run-2",
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		ArtifactKey: "output",
		Producer:    model.JSONData{"taskName": "train"},
	}

	first, firstArtifactTask, err := store.CreateArtifactWithTask(
		newArtifact(),
		firstLink,
		"operation-task-scope-1",
	)
	require.NoError(t, err)

	// Use a different generated UUID for the second physical artifact.
	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID2, nil)

	second, secondArtifactTask, err := store.CreateArtifactWithTask(
		newArtifact(),
		secondLink,
		"operation-task-scope-1",
	)
	require.NoError(t, err)

	assert.NotEqual(t, first.UUID, second.UUID)
	assert.NotEqual(t, firstArtifactTask.UUID, secondArtifactTask.UUID)

	var artifactCount, linkCount, identityCount int

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifacts").Scan(&artifactCount),
	)

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifact_tasks").Scan(&linkCount),
	)

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifact_write_identities").Scan(&identityCount),
	)

	assert.Equal(t, 2, artifactCount)
	assert.Equal(t, 2, linkCount)
	assert.Equal(t, 2, identityCount)
}

func TestCreateArtifactWithTask_DifferentNamespaceCreatesDistinctWrite(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	firstArtifact := &model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Model),
		URI:       strPTR("s3://bucket/output-model"),
		Name:      "output-model",
	}

	secondArtifact := &model.Artifact{
		Namespace: "ns2",
		Type:      model.ArtifactType(apiv2.Artifact_Model),
		URI:       strPTR("s3://bucket/output-model"),
		Name:      "output-model",
	}

	newLink := func() *model.ArtifactTask {
		return &model.ArtifactTask{
			TaskID:      "task-1",
			RunUUID:     "run-1",
			Type:        model.IOType(apiv2.IOType_OUTPUT),
			ArtifactKey: "output",
			Producer:    model.JSONData{"taskName": "train"},
		}
	}

	first, firstArtifactTask, err := store.CreateArtifactWithTask(
		firstArtifact,
		newLink(),
		"operation-namespace-scope-1",
	)
	require.NoError(t, err)

	// Use a different generated UUID for the second physical artifact.
	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID2, nil)

	second, secondArtifactTask, err := store.CreateArtifactWithTask(
		secondArtifact,
		newLink(),
		"operation-namespace-scope-1",
	)
	require.NoError(t, err)

	assert.NotEqual(t, first.UUID, second.UUID)
	assert.NotEqual(t, firstArtifactTask.UUID, secondArtifactTask.UUID)

	var artifactCount, linkCount, identityCount int

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifacts").Scan(&artifactCount),
	)

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifact_tasks").Scan(&linkCount),
	)

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifact_write_identities").Scan(&identityCount),
	)

	assert.Equal(t, 2, artifactCount)
	assert.Equal(t, 2, linkCount)
	assert.Equal(t, 2, identityCount)
}

func TestCreateArtifactWithTask_DifferentArtifactKeyReturnsConflict(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	newArtifact := func() *model.Artifact {
		return &model.Artifact{
			Namespace: "ns1",
			Type:      model.ArtifactType(apiv2.Artifact_Model),
			URI:       strPTR("s3://bucket/output-model"),
			Name:      "output-model",
		}
	}

	firstLink := &model.ArtifactTask{
		TaskID:      "task-1",
		RunUUID:     "run-1",
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		ArtifactKey: "output-a",
		Producer:    model.JSONData{"taskName": "train"},
	}

	secondLink := &model.ArtifactTask{
		TaskID:      "task-1",
		RunUUID:     "run-1",
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		ArtifactKey: "output-b",
		Producer:    model.JSONData{"taskName": "train"},
	}

	_, _, err := store.CreateArtifactWithTask(
		newArtifact(),
		firstLink,
		"operation-artifact-key-1",
	)
	require.NoError(t, err)

	// Use a different generated UUID for the second physical artifact.
	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID2, nil)

	_, _, err = store.CreateArtifactWithTask(
		newArtifact(),
		secondLink,
		"operation-artifact-key-1",
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists with a different payload")
	requireUserErrorCode(t, err, codes.InvalidArgument)

	var artifactCount, linkCount, identityCount int

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifacts").Scan(&artifactCount),
	)

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifact_tasks").Scan(&linkCount),
	)

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifact_write_identities").Scan(&identityCount),
	)

	assert.Equal(t, 1, artifactCount)
	assert.Equal(t, 1, linkCount)
	assert.Equal(t, 1, identityCount)
}

func TestCreateArtifactWithTask_DifferentIterationReturnsConflict(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	newArtifact := func() *model.Artifact {
		return &model.Artifact{
			Namespace: "ns1",
			Type:      model.ArtifactType(apiv2.Artifact_Model),
			URI:       strPTR("s3://bucket/output-model"),
			Name:      "output-model",
		}
	}

	firstLink := &model.ArtifactTask{
		TaskID:      "task-1",
		RunUUID:     "run-1",
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		ArtifactKey: "output",
		Producer: model.JSONData{
			"taskName":  "train",
			"iteration": float64(0),
		},
	}

	secondLink := &model.ArtifactTask{
		TaskID:      "task-1",
		RunUUID:     "run-1",
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		ArtifactKey: "output",
		Producer: model.JSONData{
			"taskName":  "train",
			"iteration": float64(1),
		},
	}

	_, _, err := store.CreateArtifactWithTask(
		newArtifact(),
		firstLink,
		"operation-iteration-1",
	)
	require.NoError(t, err)

	// Use a different generated UUID for the second physical artifact.
	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID2, nil)

	_, _, err = store.CreateArtifactWithTask(
		newArtifact(),
		secondLink,
		"operation-iteration-1",
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists with a different payload")
	requireUserErrorCode(t, err, codes.InvalidArgument)

	var artifactCount, linkCount, identityCount int

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifacts").Scan(&artifactCount),
	)

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifact_tasks").Scan(&linkCount),
	)

	require.NoError(
		t,
		db.QueryRow("SELECT count(*) FROM artifact_write_identities").Scan(&identityCount),
	)

	assert.Equal(t, 1, artifactCount)
	assert.Equal(t, 1, linkCount)
	assert.Equal(t, 1, identityCount)

}

// createRetriedRunForArtifactReplay creates a terminal run and, when retried is
// true, claims it for retry so its RetryGeneration advances to 1.
func createRetriedRunForArtifactReplay(t *testing.T, db *sql.DB, d dialect.DBDialect, runID string, retried bool) {
	t.Helper()
	expStore, err := NewExperimentStore(db, util.NewFakeTimeForEpoch(), util.NewFakeUUIDGeneratorOrFatal(defaultFakeExpId, nil), d)
	require.NoError(t, err)
	_, err = expStore.CreateExperiment(&model.Experiment{Name: "exp-" + runID})
	require.NoError(t, err)
	runStore := NewRunStore(db, util.NewFakeTimeForEpoch(), d)
	_, err = runStore.CreateRun(&model.Run{
		UUID:         runID,
		ExperimentId: defaultFakeExpId,
		K8SName:      runID,
		DisplayName:  runID,
		Namespace:    "ns1",
		StorageState: model.StorageStateAvailable,
		RunDetails: model.RunDetails{
			CreatedAtInSec:          1,
			FinishedAtInSec:         100,
			State:                   model.RuntimeStateFailed,
			Conditions:              "Failed",
			WorkflowRuntimeManifest: "wf1",
		},
	})
	require.NoError(t, err)
	if retried {
		_, _, _, generation, claimErr := runStore.ClaimRunForRetry(runID, false)
		require.NoError(t, claimErr)
		require.Equal(t, int64(1), generation)
	}
}

func replayTestArtifact(name string) *model.Artifact {
	return &model.Artifact{
		Namespace: "ns1",
		Type:      model.ArtifactType(apiv2.Artifact_Model),
		URI:       strPTR("s3://bucket/" + name),
		Name:      name,
	}
}

func replayTestLink(key string) *model.ArtifactTask {
	return &model.ArtifactTask{
		TaskID:      "task-1",
		RunUUID:     "run-1",
		Type:        model.IOType(apiv2.IOType_OUTPUT),
		ArtifactKey: key,
		Producer:    model.JSONData{"taskName": "train"},
	}
}

func requireUserErrorCode(t *testing.T, err error, code codes.Code) {
	t.Helper()
	require.Error(t, err)
	var userErr *util.UserError
	require.True(t, errors.As(err, &userErr), "expected *util.UserError, got %T: %v", err, err)
	assert.Equal(t, code, userErr.ExternalStatusCode(), "unexpected status for error: %v", err)
}

func countArtifactReplayRows(t *testing.T, db *sql.DB) (artifacts, links, identities int) {
	t.Helper()
	require.NoError(t, db.QueryRow("SELECT count(*) FROM artifacts").Scan(&artifacts))
	require.NoError(t, db.QueryRow("SELECT count(*) FROM artifact_tasks").Scan(&links))
	require.NoError(t, db.QueryRow("SELECT count(*) FROM artifact_write_identities").Scan(&identities))
	return artifacts, links, identities
}

func TestCreateArtifactWithTask_ReplayAfterRetryCleanupFailsPrecondition(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()
	createRetriedRunForArtifactReplay(t, db, store.dbDialect, "run-1", false)

	_, _, err := store.CreateArtifactWithTask(replayTestArtifact("model"), replayTestLink("output"), "operation-1")
	require.NoError(t, err)

	_, _, _, _, err = NewRunStore(db, util.NewFakeTimeForEpoch(), store.dbDialect).ClaimRunForRetry("run-1", false)
	require.NoError(t, err)
	require.NoError(t, insertTaskForTest(db, "task-1", "retry"))
	require.NoError(t, NewTaskStore(db, util.NewFakeTimeForEpoch(), nil, store.dbDialect).ResetTasksForRetry("run-1", 1, []string{"task-1"}))

	var identityBefore string
	require.NoError(t, db.QueryRow("SELECT ArtifactID FROM artifact_write_identities").Scan(&identityBefore))

	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID2, nil)
	_, _, err = store.CreateArtifactWithTask(replayTestArtifact("model"), replayTestLink("output"), "operation-1")
	requireUserErrorCode(t, err, codes.FailedPrecondition)
	assert.Contains(t, err.Error(), "operation-1")

	artifacts, linkCount, identities := countArtifactReplayRows(t, db)
	assert.Equal(t, 1, artifacts)
	assert.Equal(t, 0, linkCount, "a stale replay must not restore the old output link")
	assert.Equal(t, 1, identities)
	var identityAfter string
	require.NoError(t, db.QueryRow("SELECT ArtifactID FROM artifact_write_identities").Scan(&identityAfter))
	assert.Equal(t, identityBefore, identityAfter)
}

func TestCreateArtifactWithTask_MissingLinkWithoutRetryRemainsInternal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		createRun bool
	}{
		{name: "run never retried", createRun: true},
		{name: "run row missing", createRun: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, store := initializeArtifactStore()
			defer db.Close()
			if tc.createRun {
				createRetriedRunForArtifactReplay(t, db, store.dbDialect, "run-1", false)
			}

			_, _, err := store.CreateArtifactWithTask(replayTestArtifact("model"), replayTestLink("output"), "operation-1")
			require.NoError(t, err)
			_, err = db.Exec("DELETE FROM artifact_tasks")
			require.NoError(t, err)

			_, _, err = store.CreateArtifactWithTask(replayTestArtifact("model"), replayTestLink("output"), "operation-1")
			requireUserErrorCode(t, err, codes.Internal)
			assert.Contains(t, err.Error(), "missing artifact-task link")
		})
	}
}

func TestCreateArtifactWithTask_ChangedPayloadAfterRetryCleanupStillConflicts(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()
	createRetriedRunForArtifactReplay(t, db, store.dbDialect, "run-1", false)

	_, _, err := store.CreateArtifactWithTask(replayTestArtifact("model"), replayTestLink("output"), "operation-1")
	require.NoError(t, err)
	_, _, _, _, err = NewRunStore(db, util.NewFakeTimeForEpoch(), store.dbDialect).ClaimRunForRetry("run-1", false)
	require.NoError(t, err)
	require.NoError(t, insertTaskForTest(db, "task-1", "retry"))
	require.NoError(t, NewTaskStore(db, util.NewFakeTimeForEpoch(), nil, store.dbDialect).ResetTasksForRetry("run-1", 1, []string{"task-1"}))

	_, _, err = store.CreateArtifactWithTask(replayTestArtifact("different-model"), replayTestLink("output"), "operation-1")
	requireUserErrorCode(t, err, codes.InvalidArgument)
	assert.Contains(t, err.Error(), "already exists with a different payload")
}

func TestCreateArtifactsWithTasks_StaleReplayAfterRetryCleanupFailsWholeBatch(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()
	createRetriedRunForArtifactReplay(t, db, store.dbDialect, "run-1", false)

	_, _, err := store.CreateArtifactWithTask(replayTestArtifact("model"), replayTestLink("output"), "operation-1")
	require.NoError(t, err)
	_, _, _, _, err = NewRunStore(db, util.NewFakeTimeForEpoch(), store.dbDialect).ClaimRunForRetry("run-1", false)
	require.NoError(t, err)
	require.NoError(t, insertTaskForTest(db, "task-1", "retry"))
	require.NoError(t, NewTaskStore(db, util.NewFakeTimeForEpoch(), nil, store.dbDialect).ResetTasksForRetry("run-1", 1, []string{"task-1"}))

	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID2, nil)
	_, _, err = store.CreateArtifactsWithTasks(
		[]*model.Artifact{replayTestArtifact("new-attempt-model"), replayTestArtifact("model")},
		[]*model.ArtifactTask{replayTestLink("new-output"), replayTestLink("output")},
		[]string{"operation-2", "operation-1"},
	)
	requireUserErrorCode(t, err, codes.FailedPrecondition)

	artifacts, linkCount, identities := countArtifactReplayRows(t, db)
	assert.Equal(t, 1, artifacts, "the fresh item must roll back with the stale one")
	assert.Equal(t, 0, linkCount)
	assert.Equal(t, 1, identities)
}

type artifactMetadataCounter int

func (calls *artifactMetadataCounter) MarshalJSON() ([]byte, error) {
	(*calls)++
	return []byte(`"requested"`), nil
}

func TestFindOrCreateArtifactWithTask_ReusesLegacyRowWithoutRepeatedMarshaling(t *testing.T) {
	db, store := initializeArtifactStore()
	defer db.Close()

	artifact := model.Artifact{
		Namespace: "ns1", Name: "model", URI: strPTR("s3://bucket/model"),
		Type: model.ArtifactType(apiv2.Artifact_Model),
	}
	for _, id := range []string{artifactUUID1, artifactUUID2} {
		store.uuid = util.NewFakeUUIDGeneratorOrFatal(id, nil)
		artifact.Metadata = model.JSONData{"version": id}
		_, err := store.CreateArtifact(&artifact)
		require.NoError(t, err)
	}
	store.uuid = util.NewFakeUUIDGeneratorOrFatal(artifactUUID3, nil)
	artifact.Metadata = model.JSONData{"version": "requested"}
	legacy, err := store.CreateArtifact(&artifact)
	require.NoError(t, err)
	require.Nil(t, legacy.IdentityKey)

	var calls artifactMetadataCounter
	artifact.Metadata = model.JSONData{"version": &calls}
	reused, link, err := store.FindOrCreateArtifactWithTask(&artifact, &model.ArtifactTask{
		TaskID: "task-1", RunUUID: "run-1", ArtifactKey: "model", Type: model.IOType(apiv2.IOType_OUTPUT),
	})
	require.NoError(t, err)
	require.Equal(t, legacy.UUID, reused.UUID)
	require.Equal(t, legacy.UUID, link.ArtifactID)
	require.Equal(t, 1, int(calls), "request metadata should be serialized once for the identity")
}

func TestLegacyArtifactSkipsUnrelatedMetadata(t *testing.T) {
	artifact := model.Artifact{
		Namespace: "ns1", Name: "model", URI: strPTR("s3://bucket/model"),
		Type: model.ArtifactType(apiv2.Artifact_Model), Metadata: model.JSONData{"version": "requested"},
	}
	key, err := computeArtifactIdentityKey(&artifact)
	require.NoError(t, err)

	var calls artifactMetadataCounter
	candidate := artifact
	candidate.Metadata = model.JSONData{"version": &calls}
	otherType, otherName, otherDescription := candidate, candidate, candidate
	otherType.Type = model.ArtifactType(apiv2.Artifact_Artifact)
	otherName.Name = "other"
	otherDescription.Description = "other"

	for _, unrelated := range []*model.Artifact{&otherType, &otherName, &otherDescription} {
		require.False(t, matchesLegacyArtifact(&artifact, unrelated, key))
	}
	require.Zero(t, int(calls), "unrelated metadata should not be serialized")
	require.True(t, matchesLegacyArtifact(&artifact, &candidate, key))
	require.Equal(t, 1, int(calls))
}
