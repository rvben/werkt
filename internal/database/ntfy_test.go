package database_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rvben/werkt/internal/domain"
	"github.com/rvben/werkt/internal/service"
)

// A topic replays its cached messages on every connection, so a message that
// stops the subscription hides every message behind it for as long as the topic
// keeps it.
func TestAnNtfyMessageThatCannotBeStoredDoesNotHideTheNext(t *testing.T) {
	ctx := testContext(t)
	plane := newControlPlane(t, ctx)
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		_, _ = fmt.Fprintln(response, `{"id":"bad","time":1767225600,"event":"message","topic":"alerts","message":"before\u0000after"}`)
		_, _ = fmt.Fprintln(response, `{"id":"good","time":1767225601,"event":"message","topic":"alerts","message":"hello"}`)
		response.(http.Flusher).Flush()
		<-request.Context().Done()
	}))
	defer server.Close()
	plane.submit(t, ctx, "dep-ntfy", fmt.Sprintf(`apiVersion: werkt.dev/v1
kind: Automation
metadata:
  name: listener
  project: tests
triggers:
  - id: alerts
    type: ntfy
    config:
      server: %s
      topic: alerts
%s`, server.URL, shellRuntime), "true")
	if value := plane.deployed(t, ctx, "dep-ntfy"); value.Status != domain.DeploymentSucceeded {
		t.Fatalf("deployment = %s: %s", value.Status, value.Error)
	}
	until(t, ctx, service.NewNtfyReconciler(plane.store).Run, func() bool {
		var queued int
		if err := plane.admin.QueryRow(context.Background(), `SELECT count(*) FROM events WHERE external_id = 'good'`).Scan(&queued); err != nil {
			t.Fatal(err)
		}
		return queued == 1
	})
}
