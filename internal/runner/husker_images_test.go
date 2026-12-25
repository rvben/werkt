package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// An import can take many minutes. Only a run that needs that same image waits
// for it, and no longer than its own deadline.
func TestAnImageImportHoldsUpOnlyWhoNeedsThatImage(t *testing.T) {
	const slow, ready = "registry.example/slow@sha256:1", "registry.example/ready@sha256:2"
	importing, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch {
		case request.Method == http.MethodGet && strings.HasSuffix(request.URL.Path, "/"+huskerImageName(ready)):
			writeJSON(t, response, imageResponse{Name: huskerImageName(ready), SourcePath: "oci://" + ready})
		case request.Method == http.MethodGet:
			writeJSONStatus(t, response, http.StatusNotFound, map[string]string{"kind": "image_not_found"})
		default:
			var body importOCIImageRequest
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
				t.Errorf("decode image import: %v", err)
			}
			close(importing)
			<-release
			writeJSONStatus(t, response, http.StatusCreated, imageResponse{Name: body.Name, SourcePath: "oci://" + body.Reference})
		}
	}))
	defer server.Close()
	runner, err := NewHuskerRunner(HuskerConfig{URL: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	ensure := func(ctx context.Context, reference string) <-chan error {
		done := make(chan error, 1)
		go func() { _, err := runner.ensureOCIImage(ctx, reference); done <- err }()
		return done
	}
	imported := ensure(t.Context(), slow)
	<-importing

	select {
	case err := <-ensure(t.Context(), ready):
		if err != nil {
			t.Error(err)
		}
	case <-time.After(2 * time.Second):
		t.Error("an available image waited for another image's import")
	}
	short, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	select {
	case err := <-ensure(short, slow):
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("waiting past the deadline: error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("the wait for an image outlived the deadline of who waited")
	}
	close(release)
	if err := <-imported; err != nil {
		t.Error(err)
	}
}
