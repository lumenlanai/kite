package relay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

type readyzObjectStore struct {
	ext.ObjectStore
	data, readData          []byte
	err, readErr, deleteErr error
	backend, bucket         string
}

func (s *readyzObjectStore) Backend() string {
	if s.backend == "" {
		return "memory"
	}
	return s.backend
}
func (s *readyzObjectStore) Bucket() string { return s.bucket }

func (s *readyzObjectStore) Put(_ context.Context, _ string, data []byte, _ string) error {
	if s.err != nil {
		return s.err
	}
	s.data = data
	return nil
}

func (s *readyzObjectStore) Get(context.Context, string) ([]byte, error) {
	if s.readErr != nil {
		return nil, s.readErr
	}
	if s.readData != nil {
		return s.readData, nil
	}
	return s.data, nil
}
func (s *readyzObjectStore) Delete(context.Context, string) error { return s.deleteErr }

func TestReadyzReportsObjectStorageCode(t *testing.T) {
	a := newTestApp()
	store := &readyzObjectStore{}
	a.groupObjects = newObjectStorage(store, "")
	router := gin.New()
	a.RegisterRoutes(router)
	check := func(want string) {
		t.Helper()
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"objectStorage":"`+want+`"`) {
			t.Fatalf("readyz returned %d %s, want 200 and objectStorage=%q", response.Code, response.Body, want)
		}
	}
	_ = a.groupObjects.probe(t.Context())
	check("")
	store.err = os.ErrPermission
	_ = a.groupObjects.probe(t.Context())
	check("denied")
	a.groupObjects.view.CheckedAt = time.Now().Add(-11 * time.Minute)
	check("stale")
}
