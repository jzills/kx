package diagnostics

import (
	"errors"
	"reflect"
	"testing"
)

// kubeletGone is what the kubelet answers, with a 200, for the log of an
// instance it has already collected. Captured from a live cluster.
const kubeletGone = "unable to retrieve container logs for containerd://1b1b951a379f508f728e11d2ea9cc32e5cb90a0ccb7fd63099f0ff610fc74387"

// instances answers a log request from a fixed body per instance, and records
// which instances were asked for.
type instances struct {
	previous, current string
	previousErr       error
	asked             []bool
}

func (i *instances) fetch(previous bool) ([]byte, error) {
	i.asked = append(i.asked, previous)
	if previous {
		return []byte(i.previous), i.previousErr
	}
	return []byte(i.current), nil
}

// A container caught Terminated between a crash and its restart has a
// "previous" instance the kubelet already collected, and the kubelet answers
// for it with a sentence of its own. kx diag printed that sentence as the
// container's log, in place of the crashed instance's real lines.
func TestLogTailSkipsTheKubeletsAnswerForACollectedInstance(t *testing.T) {
	logs := &instances{
		previous: kubeletGone + "\n",
		current:  "starting\nFATAL: exiting\n",
	}

	lines, source := logTail("Terminated", logs.fetch)

	if want := []string{"starting", "FATAL: exiting"}; !reflect.DeepEqual(lines, want) {
		t.Errorf("lines = %q, want the current instance's %q", lines, want)
	}
	if source != "current" {
		t.Errorf("source = %q, want %q", source, "current")
	}
	if want := []bool{true, false}; !reflect.DeepEqual(logs.asked, want) {
		t.Errorf("asked for previous=%v, want %v: previous first, then current", logs.asked, want)
	}
}

// When neither instance has a log, the kubelet's sentence is still not one:
// the report shows no LOGS section rather than a line no container wrote.
func TestLogTailHasNothingWhenOnlyTheKubeletAnswered(t *testing.T) {
	logs := &instances{previous: kubeletGone, current: kubeletGone}

	lines, source := logTail("Waiting", logs.fetch)

	if lines != nil || source != "" {
		t.Errorf("logTail = %q from %q, want no lines and no source", lines, source)
	}
}

// The control for the two above: a previous instance with a real log is still
// preferred, so the skip is not what made them pass. A container that prints
// the kubelet's sentence among its own lines wrote it itself, and keeps it.
func TestLogTailPrefersThePreviousInstancesOwnLines(t *testing.T) {
	for name, previous := range map[string]string{
		"an ordinary log":                "boot\npanic: nil map\n",
		"the sentence among other lines": kubeletGone + "\npanic: nil map\n",
	} {
		t.Run(name, func(t *testing.T) {
			logs := &instances{previous: previous, current: "restarted\n"}

			lines, source := logTail("Waiting", logs.fetch)

			if source != "previous" {
				t.Fatalf("source = %q, want %q", source, "previous")
			}
			if len(lines) != 2 || lines[1] != "panic: nil map" {
				t.Errorf("lines = %q, want the previous instance's two lines", lines)
			}
			if len(logs.asked) != 1 {
				t.Errorf("asked %d times, want 1: current is not read once previous has a log", len(logs.asked))
			}
		})
	}
}

// The order logTail inherited from fetchLogTail: a running container is asked
// for its current log only, and an error or an empty body falls through.
func TestLogTailOrderAndFallback(t *testing.T) {
	running := &instances{previous: "old\n", current: "serving\n"}
	if lines, source := logTail("Running", running.fetch); source != "current" || len(lines) != 1 || lines[0] != "serving" {
		t.Errorf("running: %q from %q, want the current line", lines, source)
	}
	if want := []bool{false}; !reflect.DeepEqual(running.asked, want) {
		t.Errorf("running: asked for previous=%v, want %v", running.asked, want)
	}

	failed := &instances{previous: "ignored\n", previousErr: errors.New("previous terminated container not found"), current: "serving\n"}
	if lines, source := logTail("Waiting", failed.fetch); source != "current" || len(lines) != 1 {
		t.Errorf("after an error: %q from %q, want the current line", lines, source)
	}

	empty := &instances{previous: " \n", current: "serving\n"}
	if _, source := logTail("Waiting", empty.fetch); source != "current" {
		t.Errorf("after an empty body: source = %q, want %q", source, "current")
	}
}
