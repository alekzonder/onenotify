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
	"unicode"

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
	for i, src := range cfg.Sources {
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
		if err := intakeSource(cfg, q, channels, src, i+1, files, now, log, &done); err != nil {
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

// intakeSource takes the files of one source: index is its place in the
// config, from 1. Only an error of the queue is returned.
func intakeSource(cfg *config.Config, q *queue.Queue, channels []*config.Channel, src config.Source, index int,
	files []string, now time.Time, log *slog.Logger, done *intaken) error {
	var rejected []rejection
	var queueErr error
	for _, name := range files {
		path := filepath.Join(src.Path, name)
		data, info, err := readEvent(path, int64(cfg.Limits.Event))
		var rej errRejected
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue // taken away by someone else between listing and reading
		case errors.As(err, &rej):
			rejected = append(rejected, rejection{name: name, reason: rej.reason})
			continue
		case err != nil:
			log.Warn("cannot read an event; it waits", "file", path, "error", err)
			done.unread++
			continue
		}
		if queueErr = takeOne(cfg, q, channels, src, path, data, info, now, log, done); queueErr != nil {
			break
		}
	}
	// Also when the queue failed on an event: the entries would be gone on the
	// next run otherwise, and nobody would hear of them.
	if err := removeRejected(cfg, q, channels, src, index, rejected, now, log, done); queueErr == nil {
		queueErr = err
	}
	return queueErr
}

// removeRejected tells the owner about the entries that are not event files
// and removes them, in this order: an entry is removed only when the notice
// about it is in the queue of every channel, as an event is.
func removeRejected(cfg *config.Config, q *queue.Queue, channels []*config.Channel, src config.Source, index int,
	rejected []rejection, now time.Time, log *slog.Logger, done *intaken) error {
	if len(rejected) == 0 {
		return nil
	}
	notice := rejectedNotice(cfg, src, index, rejected, now)
	for _, ch := range channels {
		if err := q.Enqueue(ch.Name, notice); err != nil {
			return fmt.Errorf("cannot queue the notice about rejected entries for channel %s: %w", ch.Name, err)
		}
	}
	for _, r := range rejected {
		path := filepath.Join(src.Path, r.name)
		// Unlink, not rmdir: a directory put under the name meanwhile stays.
		if err := syscall.Unlink(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn("an entry of the source is not an event file and cannot be removed",
				"file", path, "reason", r.reason, "error", err)
			done.unread++
			continue
		}
		log.Warn("an entry of the source is not an event file; removed without reading it",
			"file", path, "reason", r.reason)
		done.rejected++
	}
	return nil
}

// readEvent reads an event file without following a link and without waiting
// on a pipe. It reads at most limit bytes: a larger file is rejected. The
// info is that of the file that was read.
func readEvent(path string, limit int64) ([]byte, fs.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, errRejected{kind(info.Mode())}
	}
	f, info, err := openEvent(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	if info.Size() > limit {
		return nil, nil, errRejected{fmt.Sprintf("%d bytes, the limit is %d (limits.event)", info.Size(), limit)}
	}
	data, err := readLimited(f, limit)
	return data, info, err
}

// openEvent opens what lies under the name now, whatever it was a moment
// ago: the entry may have been replaced since it was looked at. A link is
// not followed, a pipe and a file someone holds a lease on are not waited
// for, and anything but a regular file is rejected.
func openEvent(path string) (*os.File, fs.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, nil, errRejected{kind(fs.ModeSymlink)}
	}
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, nil, errRejected{kind(info.Mode())}
	}
	return f, info, nil
}

// readLimited reads at most limit bytes; a file that grew past the limit
// after its size was looked at is rejected.
func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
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
func rejectedNotice(cfg *config.Config, src config.Source, index int, rejected []rejection, now time.Time) message.Message {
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
	notice := message.NewSend(cfg.Host, title, strings.Join(lines, "\n"), module.LevelWarning,
		[]string{"onenotify"}, now, time.Duration(cfg.Queue.TTL))
	// The notices of one run are made at the same moment: the number of the
	// source keeps their ids, and so their files in the queue, apart.
	notice.ID += fmt.Sprintf("-source%d", index)
	return notice
}

// printableName keeps a file name someone else chose on one short line:
// nothing that ends a line or changes the direction of the text.
func printableName(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(name, "?"))
	if runes := []rune(name); len(runes) > 100 {
		name = string(runes[:100]) + "…"
	}
	return name
}

// takeOne queues one event and removes it from the source. Only an error of
// the queue is returned.
func takeOne(cfg *config.Config, q *queue.Queue, channels []*config.Channel, src config.Source,
	path string, data []byte, info fs.FileInfo, now time.Time, log *slog.Logger, done *intaken) error {
	msg, err := message.FromSource(data, cfg.Host, src.Config, time.Duration(cfg.Queue.TTL), now)
	if err != nil {
		if ferr := q.FailRaw(queue.Unreadable, filepath.Base(path), data); ferr != nil {
			return fmt.Errorf("cannot move an unreadable event to the failed store: %w", ferr)
		}
		log.Warn("a file in the source is not an event; moved to the failed store",
			"file", path, "error", err)
	} else {
		for _, ch := range channels {
			if err := q.Enqueue(ch.Name, msg); err != nil {
				return fmt.Errorf("cannot queue event %s for channel %s: %w", msg.ID, ch.Name, err)
			}
		}
		log.Info("event taken", "id", msg.ID, "level", msg.Level, "title", msg.Title, "channels", len(channels))
	}
	replaced, err := removeTaken(path, info)
	if err != nil {
		return err
	}
	done.taken++
	if replaced {
		// The writer of the source did this. What was read is in the queue;
		// what lies under the name now is not touched.
		log.Warn("an event was replaced while it was taken; what replaced it is left in the source", "file", path)
		done.unread++
	}
	return nil
}

// removeTaken removes an event that was queued. read is the file that was
// read. An event that stays although it was queued would be delivered again
// on every run, so that is an error that stops the run. It is not one when
// something else lies under the name by now: whoever writes into the source
// can put a directory there, and must not stop the run that way.
func removeTaken(path string, read fs.FileInfo) (replaced bool, err error) {
	// Unlink, not rmdir: a directory put under the name meanwhile stays.
	err = syscall.Unlink(path)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	now, lerr := os.Lstat(path)
	if lerr != nil || !os.SameFile(read, now) {
		return true, nil
	}
	return false, fmt.Errorf("cannot remove a taken event (it would be delivered again): %w",
		&fs.PathError{Op: "unlink", Path: path, Err: err})
}
