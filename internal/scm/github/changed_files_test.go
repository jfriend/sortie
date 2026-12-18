package github

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sortie-ai/sortie/internal/domain"
)

func TestListChangedFiles_PaginatesAndParses(t *testing.T) {
	t.Parallel()

	const page1 = `[{"filename":"src/main.go","status":"modified","additions":10,"deletions":2,"previous_filename":""}]`
	const page2 = `[{"filename":"src/renamed.go","status":"renamed","additions":1,"deletions":4,"previous_filename":"secrets/token"}]`

	var pages int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("per_page") != "100" {
			t.Errorf("per_page = %q, want 100", r.URL.Query().Get("per_page"))
		}
		if !strings.HasSuffix(r.URL.Path, "/repos/acme/widgets/pulls/7/files") {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		pages++
		if r.URL.Query().Get("page") == "" || r.URL.Query().Get("page") == "1" {
			next := fmt.Sprintf("http://%s/repos/acme/widgets/pulls/7/files?per_page=100&page=2", r.Host)
			w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next"`, next))
			_, _ = w.Write([]byte(page1))
			return
		}
		_, _ = w.Write([]byte(page2))
	}))
	t.Cleanup(srv.Close)

	adapter := newTestSCMAdapter(t, srv.URL)
	got, err := adapter.ListChangedFiles(t.Context(), 7, "acme", "widgets")
	if err != nil {
		t.Fatalf("ListChangedFiles: %v", err)
	}
	if pages != 2 {
		t.Errorf("pages fetched = %d, want 2", pages)
	}
	want := []domain.PRChangedFile{
		{Path: "src/main.go", ChangeType: "modified", Additions: 10, Deletions: 2},
		{Path: "src/renamed.go", PreviousPath: "secrets/token", ChangeType: "renamed", Additions: 1, Deletions: 4},
	}
	if len(got) != len(want) {
		t.Fatalf("files = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("files[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestListChangedFiles_ParseError(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message":"not a list"}`))
	}))
	t.Cleanup(srv.Close)

	adapter := newTestSCMAdapter(t, srv.URL)
	_, err := adapter.ListChangedFiles(t.Context(), 7, "acme", "widgets")
	assertSCMErrorKind(t, err, domain.ErrSCMPayload)
}

func TestListChangedFiles_Empty(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(srv.Close)

	adapter := newTestSCMAdapter(t, srv.URL)
	got, err := adapter.ListChangedFiles(t.Context(), 7, "acme", "widgets")
	if err != nil {
		t.Fatalf("ListChangedFiles: %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Errorf("files = %#v, want an empty non-nil slice", got)
	}
}
