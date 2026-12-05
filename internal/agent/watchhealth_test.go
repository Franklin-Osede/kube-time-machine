package agent

import (
	"errors"
	"io"
	"testing"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestWatchHealth(t *testing.T) {
	forbidden := k8serrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "", errors.New("denied"))
	clock := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	rv := "100"
	newTracker := func() *watchHealth {
		w := newWatchHealth("configmaps", func() string { return rv })
		w.now = func() time.Time { return clock }
		w.setTolerance(time.Minute)
		return w
	}

	// The reflector treats 410 Gone like Expired; NewGone is deprecated, so build it.
	gone := &k8serrors.StatusError{ErrStatus: metav1.Status{Reason: metav1.StatusReasonGone, Code: 410}}

	t.Run("errors that end a watch normally do not count", func(t *testing.T) {
		w := newTracker()
		for _, err := range []error{io.EOF, io.ErrUnexpectedEOF, k8serrors.NewResourceExpired("too old"), gone} {
			w.observe(err)
		}
		clock = clock.Add(time.Hour)
		if !w.healthy() {
			t.Fatal("benign watch endings marked the watch unhealthy")
		}
	})

	t.Run("a brief failure within the tolerance stays healthy", func(t *testing.T) {
		w := newTracker()
		w.observe(forbidden)
		clock = clock.Add(59 * time.Second)
		if !w.healthy() {
			t.Fatal("unhealthy inside the tolerance")
		}
	})

	t.Run("errors past the tolerance with no sync fail, a sync recovers", func(t *testing.T) {
		w := newTracker()
		w.observe(forbidden)
		clock = clock.Add(30 * time.Second)
		w.observe(forbidden) // the streak started at the first error
		clock = clock.Add(31 * time.Second)
		if w.healthy() {
			t.Fatal("healthy after errors persisted past the tolerance")
		}
		rv = "250" // a relist succeeded
		if !w.healthy() {
			t.Fatal("still unhealthy after a successful sync")
		}
		w.observe(forbidden) // a new streak starts from now
		clock = clock.Add(30 * time.Second)
		if !w.healthy() {
			t.Fatal("a new streak inherited the old start time")
		}
	})
}
