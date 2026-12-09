package deliver

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A source may be written by someone onenotify does not trust (a container
// of a product). Whatever lies there, the run takes the good events, reads
// nothing but regular files and goes on to deliver.

func TestIntakeSkipsALinkToADirectory(t *testing.T) {
	e := newEnv(t)
	if err := os.Mkdir(e.path("elsewhere"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(e.path("elsewhere"), e.path("events", "a.json")); err != nil {
		t.Fatal(err)
	}
	good := e.event(1, "fail")
	rep, err := e.runOpt(Options{}, e.channel("a"))
	if err != nil {
		t.Fatalf("a link in the source must not fail the run: %v", err)
	}
	if rep.Ingested != 1 || rep.Rejected != 1 || !strings.Contains(e.receivedIDs("a"), good) {
		t.Errorf("report = %+v, received %q", rep, e.receivedIDs("a"))
	}
	if len(e.files("events")) != 0 {
		t.Errorf("left in the source: %v", e.files("events"))
	}
	if _, err := os.Stat(e.path("elsewhere")); err != nil {
		t.Errorf("the target of the link must stay: %v", err)
	}
}

func TestIntakeSkipsALinkToAFile(t *testing.T) {
	e := newEnv(t)
	// A real event outside the source: following the link would deliver it.
	e.event(7, "fail")
	outside := e.path("outside.json")
	if err := os.Rename(e.path("events", e.files("events")[0]), outside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, e.path("events", "a.json")); err != nil {
		t.Fatal(err)
	}
	rep, err := e.runOpt(Options{}, e.channel("a"))
	if err != nil {
		t.Fatal(err)
	}
	if rep.Ingested != 0 || rep.Rejected != 1 {
		t.Errorf("report = %+v", rep)
	}
	for _, req := range e.received("a") {
		if strings.Contains(req.Message.Title, "rule7") {
			t.Errorf("the target of a link was read as an event: %+v", req.Message)
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Errorf("the target of the link must stay: %v", err)
	}
	if len(e.files("events")) != 0 || len(e.files("failed", "_unreadable")) != 0 {
		t.Errorf("source = %v, unreadable = %v", e.files("events"), e.files("failed", "_unreadable"))
	}
}

func TestIntakeSkipsAFifo(t *testing.T) {
	e := newEnv(t)
	if err := syscall.Mkfifo(e.path("events", "a.json"), 0o640); err != nil {
		t.Skipf("no named pipes here: %v", err)
	}
	good := e.event(1, "fail")
	done := make(chan struct{})
	var rep *Report
	var err error
	go func() {
		defer close(done)
		rep, err = e.runOpt(Options{}, e.channel("a"))
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the run hangs on a named pipe in the source")
	}
	if err != nil {
		t.Fatal(err)
	}
	if rep.Ingested != 1 || rep.Rejected != 1 || !strings.Contains(e.receivedIDs("a"), good) || len(e.files("events")) != 0 {
		t.Errorf("report = %+v, received %q, source = %v", rep, e.receivedIDs("a"), e.files("events"))
	}
}

func TestIntakeSkipsAnOversizedEvent(t *testing.T) {
	e := newEnv(t)
	e.extra = "limits: {event: 2KB}\n"
	big := `{"id":"big","rule":"r","transition":"fail","pad":"` + strings.Repeat("x", 4096) + `"}`
	if err := os.WriteFile(e.path("events", "20261123T100000Z-big.json"), []byte(big), 0o640); err != nil {
		t.Fatal(err)
	}
	good := e.event(1, "fail")
	rep, err := e.runOpt(Options{}, e.channel("a"))
	if err != nil {
		t.Fatal(err)
	}
	if rep.Ingested != 1 || rep.Rejected != 1 || strings.Contains(e.receivedIDs("a"), "big") || !strings.Contains(e.receivedIDs("a"), good) {
		t.Errorf("report = %+v, received %q", rep, e.receivedIDs("a"))
	}
	// Not copied anywhere: a large file must not fill the failed store.
	if len(e.files("events")) != 0 || len(e.files("failed", "_unreadable")) != 0 {
		t.Errorf("source = %v, unreadable = %v", e.files("events"), e.files("failed", "_unreadable"))
	}
}

func TestIntakeGoesOnAfterAnUnreadableSource(t *testing.T) {
	e := newEnv(t)
	// The first source is a file, not a directory.
	if err := os.WriteFile(e.path("broken"), []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	e.sources = "  - {type: onecheck, path: broken}\n  - {type: onecheck, path: events}\n"
	good := e.event(1, "fail")
	rep, err := e.runOpt(Options{}, e.channel("a"))
	if err != nil {
		t.Fatalf("an unreadable source must not fail the run: %v", err)
	}
	if rep.Ingested != 1 || rep.SourceErrors != 1 || e.receivedIDs("a") != good {
		t.Errorf("report = %+v, received %q", rep, e.receivedIDs("a"))
	}
	if !strings.Contains(e.log.String(), "cannot read the source") {
		t.Errorf("log = %s", e.log.String())
	}
}

func TestRejectedEntriesAreReportedOnce(t *testing.T) {
	e := newEnv(t)
	e.sources = "  - {type: onecheck, path: events, config: shop}\n"
	for _, name := range []string{"a.json", "b.json", "c.json"} {
		if err := os.Symlink("/etc/hostname", e.path("events", name)); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := e.runOpt(Options{}, e.channel("a"), e.channel("b"))
	if err != nil {
		t.Fatal(err)
	}
	if rep.Rejected != 3 || rep.Sent != 2 {
		t.Errorf("report = %+v", rep)
	}
	for _, ch := range []string{"a", "b"} {
		got := e.received(ch)
		if len(got) != 1 {
			t.Fatalf("%s received %d messages, want one notice", ch, len(got))
		}
		m := got[0].Message
		if m.Level != "warning" || m.Title != "[web-01] onenotify: 3 entries rejected in a source" {
			t.Errorf("%s notice = %+v", ch, m)
		}
		for _, want := range []string{"source: " + e.path("events"), "config: shop", "- a.json: a symbolic link", "- c.json: a symbolic link"} {
			if !strings.Contains(m.Text, want) {
				t.Errorf("%s text lacks %q:\n%s", ch, want, m.Text)
			}
		}
	}

	// A clean run says nothing.
	e.event(1, "fail")
	rep = e.run(e.channel("a"), e.channel("b"))
	if rep.Rejected != 0 || len(e.received("a")) != 2 {
		t.Errorf("second run: %+v, a received %q", rep, e.receivedIDs("a"))
	}
}

func TestTheNoticeNamesAtMostTenEntries(t *testing.T) {
	e := newEnv(t)
	for i := range 14 {
		if err := os.Symlink("/etc/hostname", e.path("events", fmt.Sprintf("n%02d.json", i))); err != nil {
			t.Fatal(err)
		}
	}
	e.run(e.channel("a"))
	text := e.received("a")[0].Message.Text
	if strings.Count(text, "a symbolic link") != 10 || !strings.Contains(text, "… and 4 more") {
		t.Errorf("text:\n%s", text)
	}
}

func TestRejectedEntriesWaitWhileNoChannelIsEnabled(t *testing.T) {
	e := newEnv(t)
	if err := os.Symlink("/etc/hostname", e.path("events", "a.json")); err != nil {
		t.Fatal(err)
	}
	rep, err := e.runOpt(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Rejected != 0 || len(e.files("events")) != 1 {
		t.Errorf("report = %+v, source = %v", rep, e.files("events"))
	}
}

func TestADirectoryInASourceIsLeftAlone(t *testing.T) {
	e := newEnv(t)
	if err := os.MkdirAll(e.path("events", "d.json", "inner"), 0o750); err != nil {
		t.Fatal(err)
	}
	rep := e.run(e.channel("a"))
	if rep.Rejected != 0 || rep.Total() != 0 || len(e.files("events")) != 1 {
		t.Errorf("report = %+v, source = %v", rep, e.files("events"))
	}
}

func TestSourceConfigNamesTheEvent(t *testing.T) {
	e := newEnv(t)
	e.sources = "  - {type: onecheck, path: events, config: shop}\n"
	e.event(1, "fail") // the event says config "main"
	e.run(e.channel("a"))
	if got := e.received("a")[0].Message.Title; got != "[web-01] FAIL shop/rule1" {
		t.Errorf("title = %q", got)
	}
}
