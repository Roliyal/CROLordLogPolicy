package autoattest

import "time"

// Proof reports the storage checked by the probe in its current Pod and boot.
// Only the platform attestor turns it into Node scheduling metadata.
type Proof struct {
	Version   int       `json:"version"`
	NodeName  string    `json:"nodeName"`
	PodUID    string    `json:"podUID"`
	BootID    string    `json:"bootID"`
	CachePath string    `json:"cachePath"`
	CheckedAt time.Time `json:"checkedAt"`
	Ready     bool      `json:"ready"`
	Reason    string    `json:"reason,omitempty"`
}
