package deliver

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/alekzonder/onenotify/internal/config"
	"github.com/alekzonder/onenotify/internal/fsutil"
	"github.com/alekzonder/onenotify/internal/message"
	"github.com/alekzonder/onenotify/internal/queue"
	"github.com/alekzonder/onenotify/pkg/module"
)

// SourceFiles lists the event files waiting in a source directory, oldest
// first. Names starting with a dot are files still being written. A missing
// directory has none.
func SourceFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// intaken is what an intake did.
type intaken struct {
	taken    int // events queued and removed from their source
	rejected int // entries removed without being read
	unread   int // sources and entries that could not be read and were left
}

// rejection is an entry of a source that was removed without being read.
type rejection struct {
	name, reason string
}

// errRejected marks an entry that is not an event file and must not be read.
type errRejected struct{ reason string }

func (e errRejected) Error() string { return e.reason }

// intake moves every waiting event into the queue of every enabled channel.
//
// For each event the order is: write the message into all queues (durably),
// then delete the event. An error of the queue stops the intake and leaves
// the event in its source, so nothing is lost; the caller must then not
// deliver, or a channel that did get the message would get it again on every
// run.
//
// A source is not trusted: it may be written by another user. Nothing but a
// regular file of at most limits.event is read; anything else is removed and
// reported in a notice. A source or an entry that cannot be read is logged
// and left, and never stops the other sources or the delivery.
func intake(cfg *config.Config, q *queue.Queue, now time.Time, log *slog.Logger) (intaken, error) {
	channels := cfg.EnabledChannels()
	var done intaken
	for _, src := range cfg.Sources {
		files, err := SourceFiles(src.Path)
		if err != nil {
			log.Warn("cannot read the source; its events wait", "source", src.Path, "error", err)
			done.unread++
			continue
		}
		if len(files) == 0 {
			continue
		}
		if len(channels) == 0 {
			// Not a warning: it would be repeated, and mailed by cron, on
			// every run. "onenotify validate" warns about it once.
			log.Info("events are waiting but no channel is enabled; they stay in the source",
				"source", src.Path, "events", len(files))
			continue
		}
		if err := intakeSource(cfg, q, channels, src, files, now, log, &done); err != nil {
			return done, err
		}
		// Make the removals durable: an event that comes back after a power
		// loss would be delivered a second time.
		if err := fsutil.SyncDir(src.Path); err != nil {
			log.Warn("cannot sync the source directory", "source", src.Path, "error", err)
		}
	}
	return done, nil
}

// intakeSource takes the files of one source. Only an error of the queue is
// returned.
func intakeSource(cfg *config.Config, q *queue.Queue, channels []*config.Channel, src config.Source,
	files []string, now time.Time, log *slog.Logger, done *intaken) error {
	var rejected []rejection
	for _, name := range files {
		path := filepath.Join(src.Path, name)
		data, err := readEvent(path, int64(cfg.Limits.Event))
		var rej errRejected
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue // taken away by someone else between listing and reading
		case errors.As(err, &rej):
			log.Warn("an entry of the source is not an event file; removed without reading it",
				"file", path, "reason", rej.reason)
			if rerr := os.Remove(path); rerr != nil {
				// Not in the notice: it would be sent again on every run.
				log.Warn("cannot remove the entry", "file", path, "error", rerr)
				done.unread++
				continue
			}
			rejected = append(rejected, rejection{name: name, reason: rej.reason})
			done.rejected++
			continue
		case err != nil:
			log.Warn("cannot read an event; it waits", "file", path, "error", err)
			done.unread++
			continue
		}
		if err := takeOne(cfg, q, channels, src, path, data, now, log); err != nil {
			return err
		}
		done.taken++
	}
	if len(rejected) == 0 {
		return nil
	}
	notice := rejectedNotice(cfg, src, rejected, now)
	for _, ch := range channels {
		if err := q.Enqueue(ch.Name, notice); err != nil {
			return fmt.Errorf("cannot queue the notice about rejected entries for channel %s: %w", ch.Name, err)
		}
	}
	return nil
}

// readEvent reads an event file without following a link and without waiting
// on a pipe. It reads at most limit bytes: a larger file is rejected.
func readEvent(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errRejected{kind(info.Mode())}
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		// Replaced by a link after it was looked at.
		return nil, errRejected{kind(fs.ModeSymlink)}
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// What was opened is what counts: the entry may have been replaced.
	if info, err = f.Stat(); err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errRejected{kind(info.Mode())}
	}
	if info.Size() > limit {
		return nil, errRejected{fmt.Sprintf("%d bytes, the limit is %d (limits.event)", info.Size(), limit)}
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errRejected{fmt.Sprintf("more than %d bytes (limits.event)", limit)}
	}
	return data, nil
}

// kind names what an entry is instead of a regular file.
func kind(mode fs.FileMode) string {
	switch {
	case mode&fs.ModeSymlink != 0:
		return "a symbolic link"
	case mode&fs.ModeNamedPipe != 0:
		return "a named pipe"
	case mode&fs.ModeSocket != 0:
		return "a socket"
	case mode&fs.ModeDevice != 0:
		return "a device"
	case mode.IsDir():
		return "a directory"
	}
	return "not a regular file"
}

// noticeEntries is how many rejected entries a notice names.
const noticeEntries = 10

// rejectedNotice is the message onenotify sends by itself, once per run and
// source, about entries it removed without reading.
func rejectedNotice(cfg *config.Config, src config.Source, rejected []rejection, now time.Time) message.Message {
	noun := "entries"
	if len(rejected) == 1 {
		noun = "entry"
	}
	lines := []string{"source: " + src.Path}
	if src.Config != "" {
		lines = append(lines, "config: "+src.Config)
	}
	lines = append(lines, fmt.Sprintf("rejected: %d", len(rejected)))
	for i, r := range rejected {
		if i == noticeEntries {
			lines = append(lines, fmt.Sprintf("… and %d more", len(rejected)-noticeEntries))
			break
		}
		lines = append(lines, "- "+printableName(r.name)+": "+r.reason)
	}
	lines = append(lines, "",
		"They were removed without being read. Only onecheck writes into a source:",
		"anything else there means its writer is broken or someone else writes into it.")
	title := fmt.Sprintf("onenotify: %d %s rejected in a source", len(rejected), noun)
	return message.NewSend(cfg.Host, title, strings.Join(lines, "\n"), module.LevelWarning,
		[]string{"onenotify"}, now, time.Duration(cfg.Queue.TTL))
}

// printableName keeps a file name someone else chose on one short line.
func printableName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(name, "?"))
	if runes := []rune(name); len(runes) > 100 {
		name = string(runes[:100]) + "…"
	}
	return name
}

func takeOne(cfg *config.Config, q *queue.Queue, channels []*config.Channel, src config.Source,
	path string, data []byte, now time.Time, log *slog.Logger) error {
	msg, err := message.FromSource(data, cfg.Host, src.Config, time.Duration(cfg.Queue.TTL), now)
	if err != nil {
		if ferr := q.FailRaw(queue.Unreadable, filepath.Base(path), data); ferr != nil {
			return fmt.Errorf("cannot move an unreadable event to the failed store: %w", ferr)
		}
		log.Warn("a file in the source is not an event; moved to the failed store",
			"file", path, "error", err)
		return removeSource(path)
	}
	for _, ch := range channels {
		if err := q.Enqueue(ch.Name, msg); err != nil {
			return fmt.Errorf("cannot queue event %s for channel %s: %w", msg.ID, ch.Name, err)
		}
	}
	log.Info("event taken", "id", msg.ID, "level", msg.Level, "title", msg.Title, "channels", len(channels))
	return removeSource(path)
}

func removeSource(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cannot remove a taken event (it would be delivered again): %w", err)
	}
	return nil
}
