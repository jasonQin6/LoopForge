package larkcli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// session bounds each consumer run. It rotates the stream while the injected
// token, valid for two hours, is still fresh.
const session = time.Hour

// readyTimeout bounds how long a consumer may take to report readiness.
const readyTimeout = 30 * time.Second

// readyMarker is the line lark-cli writes to stderr once events can flow.
const readyMarker = "[event] ready"

// closeGrace is how long a consumer has to exit after SIGTERM.
var closeGrace = 8 * time.Second

// Event is a running `lark-cli event consume` child for one app. Events arrive
// as NDJSON on Stdout; Done closes once the child has exited and the event bus
// it started has been stopped.
type Event struct {
	Stdout    io.Reader
	command   *Command
	ctx       context.Context
	appID     string
	env       []string
	cmd       *exec.Cmd
	ready     chan struct{}
	exited    chan struct{}
	done      chan struct{}
	readyOnce sync.Once
	stopOnce  sync.Once
	err       error
}

// prune drops stale files left in a scratch HOME. lark-cli persists state in
// its config directory (update markers, event bus files and, for tokens it
// fetches itself, DPoP keys), and the platform hands it a fresh token for
// every call, so the directory could grow for as long as the bot runs. The
// event bus directory belongs to `event stop` and is left alone.
func prune(home string) {
	cutoff := time.Now().Add(-24 * time.Hour)
	_ = filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if path != home && entry.Name() == "events" {
				return fs.SkipDir
			}
			return nil
		}
		if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(path)
		}
		return nil
	})
}

// Consume starts consuming key as the bot and returns once the stream is live.
func (c *Command) Consume(ctx context.Context, appID, secret, key string) (*Event, error) {
	if err := c.installed(); err != nil {
		return nil, err
	}
	home, err := c.home(appID)
	if err != nil {
		return nil, err
	}
	prune(home)
	token, err := c.Token(ctx, appID, secret)
	if err != nil {
		return nil, err
	}
	e := &Event{command: c, ctx: ctx, appID: appID, env: env(appID, token, home), ready: make(chan struct{}), exited: make(chan struct{}), done: make(chan struct{})}
	// A bus left behind by an earlier process still holds the app's event
	// connection and would take a share of the events.
	_ = e.stopBus(ctx)

	cmd := exec.CommandContext(ctx, c.Binary, "event", "consume", key, "--as", "bot", "--timeout", session.String())
	if err := newProcessGroup(cmd); err != nil {
		return nil, err
	}
	cmd.Env, cmd.WaitDelay = e.env, 8*time.Second
	events, feed, err := os.Pipe()
	if err != nil {
		return nil, errors.New("飞书长连接建立失败")
	}
	defer feed.Close()
	stdin, stdinFeed, err := os.Pipe()
	if err != nil {
		events.Close()
		return nil, errors.New("飞书长连接建立失败")
	}
	// A consumer treats stdin EOF as a shutdown request; keeping this end open
	// makes the run independent of whether its time bound is honoured.
	defer stdin.Close()
	// stdout and stderr are descriptors rather than Cmd pipes: a bus daemon
	// inheriting them must not be able to hold Wait or the reader open.
	log, err := os.CreateTemp(home, "consume-*.log")
	if err != nil {
		events.Close()
		stdin.Close()
		stdinFeed.Close()
		return nil, errors.New("飞书长连接建立失败")
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, feed, log
	if err := cmd.Start(); err != nil {
		events.Close()
		stdin.Close()
		stdinFeed.Close()
		log.Close()
		_ = os.Remove(log.Name())
		if errors.Is(err, exec.ErrNotFound) {
			return nil, errors.New("通知服务未安装 lark-cli，请联系管理员")
		}
		return nil, errors.New("飞书长连接建立失败")
	}
	e.cmd, e.Stdout = cmd, events
	_ = log.Close()
	go e.awaitExit(log.Name(), stdinFeed)
	go e.awaitReady(log.Name())
	select {
	case <-e.ready:
		return e, nil
	case <-e.exited:
		<-e.done
		// A stream that became ready and then ended counts as connected, the
		// same as one that drops later.
		select {
		case <-e.ready:
			return e, nil
		default:
			return nil, e.failure()
		}
	case <-ctx.Done():
		e.Close()
		return nil, ctx.Err()
	case <-time.After(readyTimeout):
		e.Close()
		return nil, errors.New("飞书事件连接就绪超时")
	}
}

// Done closes once the consumer has exited and its event bus has been stopped.
func (e *Event) Done() <-chan struct{} { return e.done }

func (e *Event) failure() error {
	if e.err == nil {
		return errors.New("飞书事件连接已断开")
	}
	return e.err
}

func (e *Event) awaitReady(logPath string) {
	for {
		if log, err := os.ReadFile(logPath); err == nil && bytes.Contains(log, []byte(readyMarker)) {
			e.readyOnce.Do(func() { close(e.ready) })
			return
		}
		select {
		case <-e.exited:
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (e *Event) awaitExit(logPath string, stdinFeed *os.File) {
	defer close(e.done)
	err := e.cmd.Wait()
	close(e.exited)
	_ = stdinFeed.Close()
	log, _ := os.ReadFile(logPath)
	_ = os.Remove(logPath)
	// The log is gone after this, so a ready marker the poller has not seen
	// yet is picked up here.
	if bytes.Contains(log, []byte(readyMarker)) {
		e.readyOnce.Do(func() { close(e.ready) })
	}
	// A termination the platform asked for is not a failure to report.
	if err != nil && e.ctx.Err() == nil {
		if env, ok := lastEnvelope(log); ok && env.Error != nil {
			e.err = newError(env.Error.Code, env.Error.Type, env.Error.Subtype)
		} else {
			e.err = errors.New("飞书事件连接已断开")
		}
	}
	_ = e.stopBus(context.Background())
}

// stopBus stops the app's event bus daemon. The bus outlives its consumers, so
// it is stopped after every session and before the next one; it lives under the
// scratch HOME, which is why the session's environment is reused.
func (e *Event) stopBus(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, e.command.Binary, "event", "stop", "--app-id", e.appID, "--force", "--json")
	if err := newProcessGroup(cmd); err != nil {
		return err
	}
	cmd.Env, cmd.WaitDelay = e.env, 5*time.Second
	return cmd.Run()
}

// Close terminates the consumer with SIGTERM, never SIGKILL, so the CLI can
// unsubscribe cleanly, and waits until its event bus is gone. A consumer that
// ignores SIGTERM is killed once the grace period passes.
func (e *Event) Close() {
	e.stopOnce.Do(func() {
		select {
		case <-e.exited:
			return
		default:
		}
		_ = terminateGroup(e.cmd)
		time.AfterFunc(closeGrace, func() {
			select {
			case <-e.exited:
				return
			default:
			}
			_ = killGroup(e.cmd)
		})
	})
	<-e.done
}
