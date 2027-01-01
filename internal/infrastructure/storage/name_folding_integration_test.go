// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// nameFoldingFields is the query service's name multi_match field list.
var nameFoldingFields = []string{
	"name_and_aliases", "name_and_aliases._2gram", "name_and_aliases._3gram",
	"name_and_aliases.folded", "name_and_aliases.folded._2gram", "name_and_aliases.folded._3gram",
}

// nameFoldingBackfillQuery selects documents the migration Job still has to rewrite.
const nameFoldingBackfillQuery = `{"query":{"bool":{"filter":[{"exists":{"field":"name_and_aliases"}}],"must_not":[{"exists":{"field":"name_and_aliases.folded"}}]}}}`

// legacyNameMapping is the current-resource name mapping before the folded subfield.
const legacyNameMapping = `{"mappings":{"properties":{"object_type":{"type":"keyword"},"name_and_aliases":{"type":"search_as_you_type"}}}}`

func readNameFoldingFile(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile("../../../charts/lfx-v2-indexer-service/files/" + name)
	require.NoError(t, err)
	return body
}

// nameFoldingRequest sends one request and decodes the JSON response without
// echoing it, since OpenSearch bodies can contain indexed values.
func nameFoldingRequest(t *testing.T, method, url, body string, out any) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, bytes.NewBufferString(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	res, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	require.Equal(t, http.StatusOK, res.StatusCode, "%s request status", method)
	if out != nil {
		require.NoError(t, json.NewDecoder(res.Body).Decode(out))
	}
}

func createNameFoldingIndex(t *testing.T, endpoint string, body []byte) string {
	t.Helper()
	index := fmt.Sprintf("name-folding-fixture-%d", time.Now().UnixNano())
	auditIndexRequest(t, http.MethodPut, endpoint+"/"+index, body, http.StatusOK)
	t.Cleanup(func() { auditIndexRequest(t, http.MethodDelete, endpoint+"/"+index, nil, http.StatusOK) })
	return index
}

func indexNameFoldingDocs(t *testing.T, endpoint, index string, docs map[string]string) {
	t.Helper()
	for id, name := range docs {
		doc, err := json.Marshal(map[string]any{"object_type": "fixture", "name_and_aliases": []string{name}})
		require.NoError(t, err)
		auditIndexRequest(t, http.MethodPut, endpoint+"/"+index+"/_doc/"+id+"?refresh=true", doc, http.StatusCreated)
	}
}

// searchNames runs the query service's name query and returns the sorted hit IDs.
func searchNames(t *testing.T, endpoint, index, name string) []string {
	t.Helper()
	query, err := json.Marshal(map[string]any{"size": 100, "query": map[string]any{"multi_match": map[string]any{
		"query": name, "type": "bool_prefix", "operator": "and", "fields": nameFoldingFields,
	}}})
	require.NoError(t, err)
	var res struct {
		Hits struct {
			Hits []struct {
				ID string `json:"_id"`
			} `json:"hits"`
		} `json:"hits"`
	}
	nameFoldingRequest(t, http.MethodPost, endpoint+"/"+index+"/_search", string(query), &res)
	ids := []string{}
	for _, hit := range res.Hits.Hits {
		ids = append(ids, hit.ID)
	}
	sort.Strings(ids)
	return ids
}

func countUnfolded(t *testing.T, endpoint, index string) int {
	t.Helper()
	var res struct {
		Count int `json:"count"`
	}
	nameFoldingRequest(t, http.MethodPost, endpoint+"/"+index+"/_count", nameFoldingBackfillQuery, &res)
	return res.Count
}

// migrateNameFolding applies the migration Job's steps to a legacy index, with
// a synchronous backfill so the test can assert its result.
func migrateNameFolding(t *testing.T, endpoint, index string) {
	t.Helper()
	url := endpoint + "/" + index
	nameFoldingRequest(t, http.MethodPost, url+"/_close", "", nil)
	nameFoldingRequest(t, http.MethodPut, url+"/_settings", string(readNameFoldingFile(t, "opensearch-name-folding-settings.json")), nil)
	nameFoldingRequest(t, http.MethodPost, url+"/_open", "", nil)
	nameFoldingRequest(t, http.MethodGet, endpoint+"/_cluster/health/"+index+"?wait_for_status=yellow&timeout=30s", "", nil)
	nameFoldingRequest(t, http.MethodPut, url+"/_mapping", string(readNameFoldingFile(t, "opensearch-name-folding-mapping.json")), nil)
	var res struct {
		Updated  int   `json:"updated"`
		Failures []any `json:"failures"`
	}
	nameFoldingRequest(t, http.MethodPost, url+"/_update_by_query?conflicts=proceed&wait_for_completion=true&refresh=true", nameFoldingBackfillQuery, &res)
	require.Empty(t, res.Failures)
	require.Positive(t, res.Updated)
}

// TestNameFolding_FreshIndex checks the create-index analyzer and subfield
// match unaccented, accented and partial name queries.
func TestNameFolding_FreshIndex(t *testing.T) {
	_, endpoint := auditIntegrationClient(t)
	var settings, mapping json.RawMessage
	require.NoError(t, json.Unmarshal(readNameFoldingFile(t, "opensearch-name-folding-settings.json"), &settings))
	require.NoError(t, json.Unmarshal(readNameFoldingFile(t, "opensearch-name-folding-mapping.json"), &mapping))
	body, err := json.Marshal(map[string]any{"settings": map[string]any{"index": settings}, "mappings": mapping})
	require.NoError(t, err)
	index := createNameFoldingIndex(t, endpoint, body)
	indexNameFoldingDocs(t, endpoint, index, map[string]string{
		"person": "Andrej Kiripolský", "other": "Andrea Kirk",
		"decomposed": "Jose\u0301 Nu\u0301n\u0303ez", // letters followed by separate combining accents
	})

	for _, query := range []string{"Andrej Kiripolsky", "andrej kiripolsky", "Kiripolsky", "Kiripol", "Andrej Kiripolský"} {
		require.Equal(t, []string{"person"}, searchNames(t, endpoint, index, query), query)
	}
	for _, query := range []string{"jose nunez", "José Núñez", "Jose\u0301 Nu\u0301n\u0303ez"} {
		require.Equal(t, []string{"decomposed"}, searchNames(t, endpoint, index, query), query)
	}
	require.Zero(t, countUnfolded(t, endpoint, index), "fresh documents get the folded subfield at index time")
}

// TestNameFolding_LegacyMigrationAndBackfill checks that the folded query is
// harmless before the migration and that the backfill reaches old documents.
func TestNameFolding_LegacyMigrationAndBackfill(t *testing.T) {
	_, endpoint := auditIntegrationClient(t)
	index := createNameFoldingIndex(t, endpoint, []byte(legacyNameMapping))
	indexNameFoldingDocs(t, endpoint, index, map[string]string{"person": "Andrej Kiripolský"})

	require.Empty(t, searchNames(t, endpoint, index, "Kiripolsky"), "legacy fields do not fold accents")
	require.Equal(t, []string{"person"}, searchNames(t, endpoint, index, "Andrej Kiripolský"), "absent folded fields do not break the query")
	require.Equal(t, 1, countUnfolded(t, endpoint, index))

	migrateNameFolding(t, endpoint, index)

	require.Zero(t, countUnfolded(t, endpoint, index))
	for _, query := range []string{"Kiripolsky", "Kiripol", "Andrej Kiripolský"} {
		require.Equal(t, []string{"person"}, searchNames(t, endpoint, index, query), query)
	}
}

// TestNameFolding_NoLostMatches checks other name searches keep every match
// after the migration and also ignore accents.
func TestNameFolding_NoLostMatches(t *testing.T) {
	_, endpoint := auditIntegrationClient(t)
	index := createNameFoldingIndex(t, endpoint, []byte(legacyNameMapping))
	indexNameFoldingDocs(t, endpoint, index, map[string]string{
		"group": "Cloud Native Computing", "project": "Kubernetes", "committee": "Comité Técnico",
	})
	queries := []string{"Cloud Native", "Kube", "Comité"}
	before := map[string][]string{}
	for _, query := range queries {
		before[query] = searchNames(t, endpoint, index, query)
		require.NotEmpty(t, before[query], query)
	}
	require.Empty(t, searchNames(t, endpoint, index, "comite tec"))

	migrateNameFolding(t, endpoint, index)

	for _, query := range queries {
		require.Equal(t, before[query], searchNames(t, endpoint, index, query), query)
	}
	require.Equal(t, []string{"committee"}, searchNames(t, endpoint, index, "comite tec"))
}
