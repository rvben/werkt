package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/rvben/werkt/internal/domain"
	"github.com/rvben/werkt/internal/notification"
)

// Every loop here panics in every iteration, because it has no store. A panic
// that leaves the loop ends the test process, as it would end the server.
func TestAPanicDoesNotEndABackgroundLoop(t *testing.T) {
	const poll = time.Millisecond
	for name, loop := range map[string]func(context.Context){
		"run worker":          NewWorker(nil, nil, "worker", poll).Run,
		"deployment worker":   NewDeploymentWorker(nil, nil, "deployments", poll).Run,
		"scheduler":           NewScheduler(nil, poll).Run,
		"ntfy reconciler":     NewNtfyReconciler(nil).Run,
		"notification worker": NewNotificationWorker(nil, notification.Config{}, nil, "", "notifications", poll, time.Hour).Run,
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			loop(ctx)
			if ctx.Err() == nil {
				t.Fatal("the loop returned before it was stopped")
			}
		})
	}
}

type panickingResolver struct{ calls chan struct{} }

func (r panickingResolver) Resolve(ctx context.Context, _ []string) (map[string]string, error) {
	select {
	case r.calls <- struct{}{}:
	case <-ctx.Done():
	}
	panic("resolver lost its mind")
}

func TestAPanicDoesNotEndAnNtfySubscription(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resolver := panickingResolver{calls: make(chan struct{})}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		NewNtfyReconciler(nil, resolver).subscribe(ctx, domain.TriggerDefinition{
			Config: json.RawMessage(`{"server": "https://ntfy.example.com", "topic": "alerts", "tokenSecret": "ntfy/token"}`),
		})
	}()
	for attempt := 1; attempt <= 2; attempt++ {
		select {
		case <-resolver.calls:
		case <-stopped:
			t.Fatalf("the subscription ended after %d attempts", attempt-1)
		}
	}
	cancel()
	<-stopped
}
