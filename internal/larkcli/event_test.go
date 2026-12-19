//go:build linux || darwin

package larkcli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// consumeScript acts as `event consume`: it forks a descendant that must die
// with it, reports readiness on stderr, emits one event and waits.
const consumeScript = `
case "$2" in
  stop) echo stop >> '%s'; exit 0;;
esac
[ "$3" = "im.message.receive_v1" ] && [ "$4" = "--as" ] && [ "$5" = "bot" ] && [ "$6" = "--timeout" ] || exit 9
[ "$LARKSUITE_CLI_APP_ID" = "cli_app" ] && [ -n "$LARKSUITE_CLI_TENANT_ACCESS_TOKEN" ] || exit 8
sleep 60 &
echo $! > '%s'
echo '[event] ready event_key=im.message.receive_v1' >&2
printf '{"type":"im.message.receive_v1","chat_id":"oc_1"}\n'
trap 'exit 0' TERM
sleep 60
`

func lineCount(path string) int {
	data, _ := os.ReadFile(path)
	text := strings.TrimSpace(string(data))
	if text == "" {
		return 0
	}
	return len(strings.Split(text, "\n"))
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func waitWritten(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
			return strings.TrimSpace(string(data))
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s was never written", path)
	return ""
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("process %d survived", pid)
}

func scratchLogs(t *testing.T, command *Command) []string {
	t.Helper()
	home, err := command.home("cli_app")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	var logs []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".log") {
			logs = append(logs, entry.Name())
		}
	}
	return logs
}

func TestConsumeStreamsEventsAndStopsTheBusAroundEachSession(t *testing.T) {
	stops, childFile := filepath.Join(t.TempDir(), "stops"), filepath.Join(t.TempDir(), "child")
	command, _ := fakeCLI(t, fmt.Sprintf(consumeScript, stops, childFile))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream, err := command.Consume(ctx, "cli_app", "the-secret", EventKey)
	if err != nil {
		t.Fatalf("consume: %v", err)
	}
	// A failing assertion must not leave the consumer behind.
	t.Cleanup(stream.Close)
	// A bus left behind by an earlier run would take a share of the events.
	if lineCount(stops) != 1 {
		t.Fatalf("stops before the session=%d", lineCount(stops))
	}
	line, err := bufio.NewReader(stream.Stdout).ReadString('\n')
	if err != nil || !strings.Contains(line, `"chat_id":"oc_1"`) {
		t.Fatalf("event %q err=%v", line, err)
	}
	child, err := strconv.Atoi(waitWritten(t, childFile))
	if err != nil {
		t.Fatal(err)
	}

	stream.Close()
	select {
	default:
		t.Fatal("Done must be closed once Close returns")
	case <-stream.Done():
	}
	if lineCount(stops) != 2 {
		t.Fatalf("stops after the session=%d", lineCount(stops))
	}
	// The npm launcher does not forward signals, so termination reaches the group.
	waitGone(t, child)
	if logs := scratchLogs(t, command); len(logs) != 0 {
		t.Fatalf("consumer log retained: %v", logs)
	}
	stream.Close()
}

func TestConsumeReturnsOnlyOnceTheStreamIsReady(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	command, _ := fakeCLI(t, fmt.Sprintf(`
case "$2" in stop) exit 0;; esac
echo $$ > '%s'
echo '[event] consuming as cli_app' >&2
sleep 60
`, pidFile))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	result := make(chan error, 1)
	go func() {
		_, err := command.Consume(ctx, "cli_app", "the-secret", EventKey)
		result <- err
	}()
	pid, err := strconv.Atoi(waitWritten(t, pidFile))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		t.Fatalf("Consume returned before the ready marker: %v", err)
	case <-time.After(700 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Consume did not return after cancellation")
	}
	waitGone(t, pid)
}

func TestConsumeReportsStartupFailures(t *testing.T) {
	command, _ := fakeCLI(t, `
case "$2" in stop) exit 0;; esac
cat >&2 <<'EOF'
[event] consuming as cli_app
{
  "ok": false,
  "identity": "bot",
  "error": {
    "type": "authentication",
    "subtype": "missing_scope",
    "code": 99991679,
    "message": "no permission for this operation"
  }
}
EOF
exit 3
`)
	stream, err := command.Consume(context.Background(), "cli_app", "the-secret", EventKey)
	var le *Error
	if stream != nil || !errors.As(err, &le) || le.Code != 99991679 || le.Kind != "authentication" || le.Class != ReasonAuthorization {
		t.Fatalf("stream=%v err=%v (%+v)", stream, err, le)
	}
	if strings.Contains(err.Error(), "no permission") {
		t.Fatalf("upstream text leaked: %v", err)
	}
}

func TestConsumeEndsWhenTheConsumerExitsOnItsOwn(t *testing.T) {
	command, _ := fakeCLI(t, `
case "$2" in stop) exit 0;; esac
echo '[event] ready event_key=im.message.receive_v1' >&2
printf '{"type":"im.message.receive_v1"}\n'
exit 0
`)
	stream, err := command.Consume(context.Background(), "cli_app", "the-secret", EventKey)
	if err != nil {
		t.Fatalf("consume: %v", err)
	}
	// A failing assertion must not leave the consumer behind.
	t.Cleanup(stream.Close)
	select {
	case <-stream.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("Done did not close after the consumer exited")
	}
	// Closing an already finished stream returns at once.
	closed := make(chan struct{})
	go func() { stream.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close blocked on a finished stream")
	}
}

func TestCloseKillsAConsumerThatIgnoresSIGTERM(t *testing.T) {
	old := closeGrace
	closeGrace = 300 * time.Millisecond
	defer func() { closeGrace = old }()
	pidFile := filepath.Join(t.TempDir(), "pid")
	command, _ := fakeCLI(t, fmt.Sprintf(`
case "$2" in stop) exit 0;; esac
trap '' TERM
echo '[event] ready event_key=im.message.receive_v1' >&2
echo $$ > '%s'
while :; do sleep 5; done
`, pidFile))
	stream, err := command.Consume(context.Background(), "cli_app", "the-secret", EventKey)
	if err != nil {
		t.Fatalf("consume: %v", err)
	}
	// A failing assertion must not leave the consumer behind.
	t.Cleanup(stream.Close)
	pid, err := strconv.Atoi(strings.TrimSpace(readFile(t, pidFile)))
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	go func() { stream.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(15 * time.Second):
		t.Fatal("Close did not escalate to SIGKILL")
	}
	waitGone(t, pid)
}

func TestConsumeReportsAMissingBinary(t *testing.T) {
	command, calls := fakeCLI(t, "exit 0\n")
	command.Binary = filepath.Join(t.TempDir(), "absent")
	_, err := command.Consume(context.Background(), "cli_app", "the-secret", EventKey)
	if err == nil || !strings.Contains(err.Error(), "未安装 lark-cli") || calls.Load() != 0 {
		t.Fatalf("err=%v token requests=%d", err, calls.Load())
	}
}

func TestConsumePrunesStaleScratchFilesButLeavesTheBus(t *testing.T) {
	command, _ := fakeCLI(t, `
case "$2" in stop) exit 0;; esac
echo '[event] ready event_key=im.message.receive_v1' >&2
exit 0
`)
	home, err := command.home("cli_app")
	if err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(home, ".config", "lark-cli", "dpop_key_v1_tat-old.enc")
	fresh := filepath.Join(home, ".config", "lark-cli", "dpop_key_v1_tat-new.enc")
	bus := filepath.Join(home, ".lark-cli", "events", "cli_app", "bus.log")
	for path, age := range map[string]time.Duration{stale: 48 * time.Hour, fresh: 0, bus: 48 * time.Hour} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := time.Now().Add(-age)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := command.Consume(context.Background(), "cli_app", "the-secret", EventKey); err != nil {
		t.Fatalf("consume: %v", err)
	}
	for path, want := range map[string]bool{stale: false, fresh: true, bus: true} {
		if _, err := os.Stat(path); (err == nil) != want {
			t.Fatalf("%s exists=%v, want %v (%v)", path, err == nil, want, err)
		}
	}
}
