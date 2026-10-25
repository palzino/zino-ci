// Package buildinfo identifies the running zino-ci process: which build it is
// and which process instance answered. Self-deploy depends on both. The old
// process must never be mistaken for its replacement (see PHASE0-SELF-DEPLOY.md).
package buildinfo

import (
	"crypto/rand"
	"encoding/hex"
	"runtime/debug"
	"sync"
	"time"
)

// Info describes the running binary and process.
type Info struct {
	// InstanceID is random per process start. Two processes never share one,
	// including two runs of the same binary.
	InstanceID string
	StartedAt  time.Time
	// Revision is the git commit embedded by `go build` (vcs.revision). It is
	// empty when the binary was built without VCS stamping (go run, tests,
	// -buildvcs=false).
	Revision string
	// RevisionTime is vcs.time, when available.
	RevisionTime string
	// Modified reports vcs.modified. Untracked files such as main.backup in
	// the deploy checkout also set it, so it is informational only.
	Modified bool
}

var (
	once    sync.Once
	current Info
)

// Current returns the identity of this process. It is computed once.
func Current() Info {
	once.Do(func() {
		current = Info{InstanceID: newInstanceID(), StartedAt: time.Now().UTC()}
		if bi, ok := debug.ReadBuildInfo(); ok {
			current.Revision, current.RevisionTime, current.Modified = vcsSettings(bi.Settings)
		}
	})
	return current
}

func vcsSettings(settings []debug.BuildSetting) (revision, revisionTime string, modified bool) {
	for _, s := range settings {
		switch s.Key {
		case "vcs.revision":
			revision = s.Value
		case "vcs.time":
			revisionTime = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	return revision, revisionTime, modified
}

func newInstanceID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand does not fail on supported platforms; fall back to the
		// clock so the ID still changes between processes.
		return "t" + hex.EncodeToString([]byte(time.Now().UTC().Format(time.RFC3339Nano)))
	}
	return hex.EncodeToString(buf)
}
