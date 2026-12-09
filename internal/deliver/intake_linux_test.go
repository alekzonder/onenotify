//go:build linux

package deliver

import (
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The writer of a source waits until onenotify has read its event and puts a
// directory that is not empty under the name: the event cannot be removed.
// That must not stop the delivery of what the other sources hold.
func TestAnEventReplacedWhileItIsTakenDoesNotStopTheRun(t *testing.T) {
	e := newEnv(t)
	e.product("shop")
	host := e.event(1, "fail")
	target := e.path("prod", "x.json")
	e.write(map[string]any{"id": "x1", "rule": "noise", "transition": "fail"}, "prod", "x.json")
	if err := os.MkdirAll(e.path("prod", ".swap", "inner"), 0o750); err != nil {
		t.Fatal(err)
	}

	watch, err := syscall.InotifyInit1(0)
	if err != nil {
		t.Skipf("no inotify here: %v", err)
	}
	defer func() { _ = syscall.Close(watch) }()
	// Fires when onenotify closes the event after reading it.
	if _, err := syscall.InotifyAddWatch(watch, target, syscall.IN_CLOSE_NOWRITE); err != nil {
		t.Skipf("no inotify here: %v", err)
	}
	swapped := make(chan error, 1)
	go func() {
		if _, err := syscall.Read(watch, make([]byte, 4096)); err != nil {
			swapped <- err
			return
		}
		if err := os.Rename(target, e.path("prod", ".read")); err != nil {
			swapped <- err
			return
		}
		swapped <- os.Rename(e.path("prod", ".swap"), target)
	}()

	_, err = e.runOpt(Options{}, e.channel("a"), e.channel("b"))
	select {
	case swapErr := <-swapped:
		if swapErr != nil {
			t.Skipf("the entry was not replaced: %v", swapErr)
		}
	case <-time.After(5 * time.Second):
		t.Skip("the entry was not replaced in time")
	}
	if err != nil {
		t.Fatalf("the writer of one source stopped the run: %v", err)
	}
	for _, channel := range []string{"a", "b"} {
		if !strings.Contains(e.receivedIDs(channel), host) {
			t.Errorf("channel %s did not get the event of the host: %q", channel, e.receivedIDs(channel))
		}
	}
	if _, err := os.Stat(e.path("prod", "x.json", "inner")); err != nil {
		t.Errorf("the directory that replaced the event must stay: %v", err)
	}
}
