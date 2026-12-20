package model

import "time"

// SingleShot is authorization for exactly one manual spike on an exact route.
type SingleShot struct {
	Duration     time.Duration
	Route        Route
	AttemptID    string
	LaunchIssued bool
	HostClaimed  bool
	ReservedAt   time.Time
	Stopped      bool
}

func (s SingleShot) Enabled() bool { return s.Duration > 0 }

// SingleShotExit is a terminal witness from the owning host. An absent
// witness (including a recovered lost host) never represents a clean exit.
type SingleShotExit struct {
	Started      bool          `json:"started"`
	StartUnknown bool          `json:"start_unknown,omitempty"`
	GroupGone    bool          `json:"group_gone"`
	Exit         *int          `json:"exit"`
	Stop         string        `json:"stop,omitempty"`
	Elapsed      time.Duration `json:"elapsed_ns"`
	UsageReceipt any           `json:"usage_receipt,omitempty"`
}
