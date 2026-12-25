//go:build !windows

package host

// joinGroup is a no-op on Unix: the executor leads its own process group.
func joinGroup(int) (func(), error) { return func() {}, nil }

// joinGroupWithIdentity is a no-op on Unix: process groups are kernel-managed.
func joinGroupWithIdentity(processIdentity) (string, func(), error) { return "", func() {}, nil }

func osQueryOwnedJob(string) (ownedJobState, error)     { return ownedJobNotApplicable, nil }
func osTerminateOwnedJob(string) (ownedJobState, error) { return ownedJobNotApplicable, nil }
func osQueryLegacyBareJob(int) (ownedJobState, error)   { return ownedJobNotApplicable, nil }
