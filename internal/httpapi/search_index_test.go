package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/Yeqingky/MailQuay/internal/httpapi/oapi"
	"github.com/Yeqingky/MailQuay/internal/search"
)

func TestGetSearchIndexReportsStatus(t *testing.T) {
	index, err := search.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	t.Cleanup(func() { _ = index.Close() })

	recorder := httptest.NewRecorder()
	server := &Server{index: index}
	server.GetSearchIndex(recorder, httptest.NewRequest(http.MethodGet, "/search/index", nil))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	var info oapi.SearchIndexInfo
	if err := json.Unmarshal(recorder.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if info.Driver != "bleve" {
		t.Errorf("driver = %q", info.Driver)
	}
	if info.MappingVersion != int(search.MappingVersion()) {
		t.Errorf("mapping version = %d", info.MappingVersion)
	}
	if !info.Available {
		t.Error("available = false")
	}
	if info.DocumentCount != 0 {
		t.Errorf("document count = %d", info.DocumentCount)
	}
}

func TestGetSearchIndexWithoutIndex(t *testing.T) {
	recorder := httptest.NewRecorder()
	server := &Server{}
	server.GetSearchIndex(recorder, httptest.NewRequest(http.MethodGet, "/search/index", nil))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	var info oapi.SearchIndexInfo
	if err := json.Unmarshal(recorder.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if info.Available {
		t.Error("available = true, want false")
	}
	if info.DocumentCount != 0 {
		t.Errorf("document count = %d", info.DocumentCount)
	}
}

func TestReindexSearchStartsTask(t *testing.T) {
	taskID := uuid.MustParse("018f0000-0000-7000-8000-000000000001")
	server := &Server{
		reindex: func(context.Context) (uuid.UUID, error) { return taskID, nil },
	}
	recorder := httptest.NewRecorder()
	server.ReindexSearch(recorder, httptest.NewRequest(http.MethodPost, "/search/reindex", nil))

	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d", recorder.Code)
	}
	var body oapi.SearchReindex
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.TaskId.String() != taskID.String() {
		t.Errorf("task id = %s, want %s", body.TaskId, taskID)
	}
}

func TestReindexSearchRejectsConcurrentRebuild(t *testing.T) {
	server := &Server{
		reindex: func(context.Context) (uuid.UUID, error) {
			return uuid.Nil, search.ErrRebuildInProgress
		},
	}
	recorder := httptest.NewRecorder()
	server.ReindexSearch(recorder, httptest.NewRequest(http.MethodPost, "/search/reindex", nil))

	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d", recorder.Code)
	}
	var body oapi.ErrorResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Error.Code != "rebuild_in_progress" {
		t.Errorf("error code = %q", body.Error.Code)
	}
}

func TestReindexSearchWithoutIndex(t *testing.T) {
	recorder := httptest.NewRecorder()
	server := &Server{}
	server.ReindexSearch(recorder, httptest.NewRequest(http.MethodPost, "/search/reindex", nil))

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", recorder.Code)
	}
	var body oapi.ErrorResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Error.Code != "search_unavailable" {
		t.Errorf("error code = %q", body.Error.Code)
	}
}
