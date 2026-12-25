//go:build windows

package host

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReconcileWindowsNativeOwnedJobSurvivesRecycledLeaderPID(t *testing.T) {
	// Spawn a live process inside a real identity-scoped Windows Job Object to
	// represent an active descendant in the original attempt's Job Object.
	jobChild := startProcIdentitySleeper(t)
	childID, err := captureProcessIdentity(jobChild.pid)
	if err != nil {
		t.Fatalf("capture job child identity: %v", err)
	}
	jobName, releaseJob, err := joinGroupWithIdentity(childID)
	if err != nil || jobName == "" {
		t.Fatalf("joinGroupWithIdentity: name=%q err=%v", jobName, err)
	}
	t.Cleanup(releaseJob)

	// Spawn a completely unrelated process whose PID represents the recycled
	// numeric PID of the original attempt's exited leader.
	unrelated := startProcIdentitySleeper(t)

	home, db, dir := seedProcIdentityAttempt(t, "att-win-native-job-recycled", 1, time.Now().UTC().Add(-time.Minute))
	if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("2h\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := persistGroupFile(filepath.Join(dir, executorGroupName), unrelated.pid); err != nil {
		t.Fatal(err)
	}
	// Record unrelated.pid with a stale leader StartID (simulating PID reuse)
	// paired with the live real Windows Job Object name.
	if err := persistProcessIdentityFile(filepath.Join(dir, executorIdentityName), processIdentity{
		PID:     unrelated.pid,
		StartID: "windows:1",
		JobName: jobName,
	}); err != nil {
		t.Fatal(err)
	}
	markers := seedAttemptResources(t, home, "att-win-native-job-recycled", dir)

	// Before deadline: native Windows Job Object is still active, so reconcile
	// must NOT settle the attempt or clean up running resources despite leader
	// PID recycling.
	if err := ReconcileWithStore(context.Background(), db, home); err != nil {
		t.Fatalf("ReconcileWithStore before deadline: %v", err)
	}
	got, err := db.GetAttempt(context.Background(), "att-win-native-job-recycled")
	if err != nil {
		t.Fatal(err)
	}
	if !LiveHost(got) || !got.EndedAt.IsZero() {
		t.Fatalf("attempt settled while native Windows Job Object was still active: %+v", got)
	}
	assertResourcesPreserved(t, markers)

	// After deadline: reconcile must terminate ONLY the owned Windows Job Object
	// (killing jobChild) while leaving unrelated (holding the recycled leader
	// PID) completely untouched, then clean up resources and settle the attempt.
	if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("1ms\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileWithStore(context.Background(), db, home); err != nil {
		t.Fatalf("ReconcileWithStore after deadline: %v", err)
	}
	select {
	case <-jobChild.done:
	case <-time.After(3 * time.Second):
		t.Fatal("active process in owned Windows Job Object was not terminated after deadline")
	}
	if !processAlive(unrelated.pid) {
		t.Fatal("unrelated process holding recycled leader PID was killed")
	}
	got, err = db.GetAttempt(context.Background(), "att-win-native-job-recycled")
	if err != nil {
		t.Fatal(err)
	}
	if LiveHost(got) || got.EndedAt.IsZero() {
		t.Fatalf("attempt not reconciled after native Windows Job Object terminated: %+v", got)
	}
	assertResourcesCleaned(t, markers)
}
