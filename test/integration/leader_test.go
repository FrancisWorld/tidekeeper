package integration

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/FrancisWorld/tidekeeper/internal/operator"
)

func leaderManager(t *testing.T, id, namespace string) manager.Manager {
	t.Helper()
	mgr, err := operator.NewManager(cfg, operator.Options{
		MetricsAddr: "0", ProbeAddr: "0",
		LeaderElect: true, LeaderElectionID: id, LeaderElectionNamespace: namespace,
		Provider: provider, Registry: prometheus.NewRegistry(),
		SkipControllerNameValidation: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return mgr
}

// TestOnlyOneReplicaLeadsAndFailoverReleasesTheLease runs two managers
// competing for one Lease. The second must stay passive until the first
// stops and releases the lease on cancellation.
func TestOnlyOneReplicaLeadsAndFailoverReleasesTheLease(t *testing.T) {
	f := newFixture(t, "leader")
	const id = "tidekeeper-test-election"

	first, second := leaderManager(t, id, f.ns), leaderManager(t, id, f.ns)
	ctxA, stopA := context.WithCancel(context.Background())
	ctxB, stopB := context.WithCancel(context.Background())
	defer stopB()
	doneA, doneB := make(chan error, 1), make(chan error, 1)

	go func() { doneA <- first.Start(ctxA) }()
	select {
	case <-first.Elected():
	case <-time.After(waitTimeout):
		t.Fatal("first replica never became leader")
	}

	go func() { doneB <- second.Start(ctxB) }()
	select {
	case <-second.Elected():
		t.Fatal("second replica became leader while the first holds the lease")
	case <-time.After(3 * time.Second):
	}

	stopA()
	if err := <-doneA; err != nil {
		t.Fatalf("first manager: %v", err)
	}
	select {
	case <-second.Elected():
	case <-time.After(waitTimeout):
		t.Fatal("second replica did not take over after the first released the lease")
	}
	stopB()
	if err := <-doneB; err != nil {
		t.Fatalf("second manager: %v", err)
	}
}
