package deliver

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// What a writer of a source can do on purpose: replace an entry while it is
// being taken, choose the id, the rule and the transition of its events.

// product adds a second source, written by someone else, to the config.
func (e *env) product(config string) {
	e.t.Helper()
	if err := os.Mkdir(e.path("prod"), 0o750); err != nil {
		e.t.Fatal(err)
	}
	e.sources = "  - {type: onecheck, path: events}\n  - {type: onecheck, path: prod, config: " + config + "}\n"
}

func (e *env) write(data any, parts ...string) {
	e.t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(e.path(parts...), raw, 0o640); err != nil {
		e.t.Fatal(err)
	}
}

func TestOpenEventDoesNotFollowALink(t *testing.T) {
	e := newEnv(t)
	e.event(1, "fail")
	link := e.path("link.json")
	if err := os.Symlink(e.path("events", e.files("events")[0]), link); err != nil {
		t.Fatal(err)
	}
	_, _, err := openEvent(link)
	var rej errRejected
	if !errors.As(err, &rej) || rej.reason != "a symbolic link" {
		t.Errorf("openEvent(link) = %v, want a rejected symbolic link", err)
	}
}

func TestOpenEventDoesNotWaitOnAPipe(t *testing.T) {
	e := newEnv(t)
	pipe := e.path("pipe.json")
	if err := syscall.Mkfifo(pipe, 0o640); err != nil {
		t.Skipf("no named pipes here: %v", err)
	}
	result := make(chan error, 1)
	go func() {
		_, _, err := openEvent(pipe)
		result <- err
	}()
	select {
	case err := <-result:
		var rej errRejected
		if !errors.As(err, &rej) || rej.reason != "a named pipe" {
			t.Errorf("openEvent(pipe) = %v, want a rejected named pipe", err)
		}
	case <-time.After(5 * time.Second):
		// Let the blocked open go, so that the test ends.
		if w, err := os.OpenFile(pipe, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			w.Close()
		}
		t.Fatal("openEvent waits for a writer of the pipe")
	}
}

func TestOpenEventRejectsADirectory(t *testing.T) {
	e := newEnv(t)
	_, _, err := openEvent(e.path("events"))
	var rej errRejected
	if !errors.As(err, &rej) || rej.reason != "a directory" {
		t.Errorf("openEvent(directory) = %v, want a rejected directory", err)
	}
}

func TestReadLimitedRejectsWhatGrewPastTheLimit(t *testing.T) {
	// The size was within the limit when the file was looked at.
	if _, err := readLimited(strings.NewReader("12345678901"), 10); !errors.As(err, new(errRejected)) {
		t.Errorf("11 bytes with a limit of 10: %v, want rejected", err)
	}
	data, err := readLimited(strings.NewReader("1234567890"), 10)
	if err != nil || string(data) != "1234567890" {
		t.Errorf("10 bytes with a limit of 10: %q, %v", data, err)
	}
}

func TestRemoveTakenLeavesWhatReplacedTheEvent(t *testing.T) {
	e := newEnv(t)
	id := e.event(1, "fail")
	path := e.path("events", id+".json")
	f, info, err := openEvent(path)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	// The writer puts a directory that is not empty under the name.
	if err := os.Rename(path, e.path("events", ".old")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.path("events", id+".json", "inner"), 0o750); err != nil {
		t.Fatal(err)
	}
	replaced, err := removeTaken(path, info)
	if err != nil || !replaced {
		t.Errorf("removeTaken = %v, %v; want replaced and no error: the run must go on", replaced, err)
	}
	if _, err := os.Stat(e.path("events", id+".json", "inner")); err != nil {
		t.Errorf("what replaced the event must stay: %v", err)
	}

	// An empty directory is not removed either: it is not what was taken.
	empty := e.path("events", "empty.json")
	if err := os.Mkdir(empty, 0o750); err != nil {
		t.Fatal(err)
	}
	if replaced, err := removeTaken(empty, info); err != nil || !replaced {
		t.Errorf("removeTaken(empty directory) = %v, %v", replaced, err)
	}
	if _, err := os.Stat(empty); err != nil {
		t.Errorf("a directory under the name of the event was removed: %v", err)
	}

	// Gone already: nothing to do.
	if replaced, err := removeTaken(e.path("events", "gone.json"), info); err != nil || replaced {
		t.Errorf("removeTaken(missing) = %v, %v", replaced, err)
	}
}

func TestRemoveTakenFailsWhenTheEventItselfStays(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes from a read-only directory")
	}
	e := newEnv(t)
	id := e.event(1, "fail")
	path := e.path("events", id+".json")
	f, info, err := openEvent(path)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := os.Chmod(e.path("events"), 0o550); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(e.path("events"), 0o750) }()
	// The same event would be taken and delivered again on every run.
	if _, err := removeTaken(path, info); err == nil {
		t.Error("an event that was queued and cannot be removed must stop the run")
	}
}

func TestIntakeLeavesAnEntryItCannotReadAndGoesOn(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	e := newEnv(t)
	locked := e.event(1, "fail")
	good := e.event(2, "fail")
	if err := os.Chmod(e.path("events", locked+".json"), 0); err != nil {
		t.Fatal(err)
	}
	rep, err := e.runOpt(Options{}, e.channel("a"))
	if err != nil {
		t.Fatalf("an entry that cannot be read must not fail the run: %v", err)
	}
	if rep.Ingested != 1 || rep.SourceErrors != 1 || rep.Rejected != 0 || e.receivedIDs("a") != good {
		t.Errorf("report = %+v, received %q", rep, e.receivedIDs("a"))
	}
	if files := e.files("events"); len(files) != 1 || files[0] != locked+".json" {
		t.Errorf("the entry must wait in the source: %v", files)
	}
}

func TestAnEventOfANamedSourceCannotReplaceAnotherMessage(t *testing.T) {
	e := newEnv(t)
	e.product("shop")
	host := e.event(1, "fail")
	// The same id as the event of the host, already expired: it would take
	// the place of the alert in the queue and go to the failed store.
	e.write(map[string]any{"id": host, "rule": "noise", "transition": "recovered",
		"at": "2026-11-23T10:00:01Z", "expires_at": "2020-01-01T00:00:00Z"}, "prod", "a.json")
	// And one that is not expired: it would be delivered instead of the alert.
	e.write(map[string]any{"id": host, "rule": "noise2", "transition": "recovered",
		"at": "2026-11-23T10:00:01Z"}, "prod", "b.json")
	// Two events of the product with one id replace one another: that is its own business.
	if _, err := e.runOpt(Options{}, e.channel("a")); err != nil {
		t.Fatal(err)
	}
	titles := map[string]string{}
	for _, req := range e.received("a") {
		titles[req.Message.ID] = req.Message.Title
	}
	if titles[host] != "[web-01] FAIL main/rule1" {
		t.Errorf("the alert of the host was replaced: %v", titles)
	}
	if titles["shop."+host] != "[web-01] RECOVERED shop/noise2" {
		t.Errorf("the event of the product must be queued under the name of its source: %v", titles)
	}
}

func TestANoticeAboutRejectedEntriesIsNotLostWithTheQueue(t *testing.T) {
	e := newEnv(t)
	if err := os.Symlink("/nonexistent", e.path("events", "0.json")); err != nil {
		t.Fatal(err)
	}
	e.event(1, "fail")
	// The queue of the channel cannot be written: a file where its directory belongs.
	if err := os.MkdirAll(e.path("spool"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.path("spool", "a"), []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := e.runOpt(Options{}, e.channel("a")); err == nil {
		t.Fatal("a queue that cannot be written must stop the run")
	}
	if err := os.Remove(e.path("spool", "a")); err != nil {
		t.Fatal(err)
	}
	rep, err := e.runOpt(Options{}, e.channel("a"))
	if err != nil {
		t.Fatal(err)
	}
	noticed := false
	for _, req := range e.received("a") {
		noticed = noticed || strings.Contains(req.Message.Title, "1 entry rejected")
	}
	if !noticed || rep.Rejected != 1 || len(e.files("events")) != 0 {
		t.Errorf("the owner never hears about the entry: report = %+v, received %q, source %v",
			rep, e.receivedIDs("a"), e.files("events"))
	}
}

func TestNoticesOfTwoSourcesDoNotShareAnID(t *testing.T) {
	e := newEnv(t)
	e.product("shop")
	for _, dir := range []string{"events", "prod"} {
		if err := os.Symlink("/nonexistent", e.path(dir, "a.json")); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := e.runOpt(Options{}, e.channel("a"))
	if err != nil {
		t.Fatal(err)
	}
	var first, second bool
	for _, req := range e.received("a") {
		first = first || strings.HasSuffix(req.Message.ID, "-source1")
		second = second || strings.HasSuffix(req.Message.ID, "-source2")
	}
	if !first || !second || rep.Rejected != 2 {
		t.Errorf("a notice per source, each with the number of its source in the id: %q, report %+v",
			e.receivedIDs("a"), rep)
	}
}

func TestPrintableNameKeepsANameOnOneShortLine(t *testing.T) {
	for name, want := range map[string]string{
		"plain.json":             "plain.json",
		"two\nlines.json":        "two lines.json",
		"bell\a\x7f.json":        "bell  .json",
		"next\u0085line":         "next line",
		"sep\u2028arator":        "sep arator",
		"right\u202eto-left":     "right to-left",
		"bad\xffutf8":            "bad?utf8",
		strings.Repeat("й", 150): strings.Repeat("й", 100) + "…",
	} {
		if got := printableName(name); got != want {
			t.Errorf("printableName(%q) = %q, want %q", name, got, want)
		}
	}
}
