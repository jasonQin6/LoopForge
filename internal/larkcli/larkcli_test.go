package larkcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeCLI installs script as the lark-cli binary and backs it with a local
// token server, returning the command and the token request counter.
func fakeCLI(t *testing.T, script string) (*Command, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["app_id"] != "cli_app" || req["app_secret"] != "the-secret" {
			t.Errorf("unexpected credentials app=%q", req["app_id"])
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"upstream detail","tenant_access_token":"tok"}`))
	}))
	t.Cleanup(server.Close)
	path := filepath.Join(t.TempDir(), "lark-cli")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return &Command{HTTP: server.Client(), Binary: path, Dir: t.TempDir(), AuthURL: server.URL}, calls
}

func TestRunInjectsTokenAndIsolatesHome(t *testing.T) {
	realHome := t.TempDir()
	t.Setenv("HOME", realHome)
	t.Setenv("LARKSUITE_CLI_APP_ID", "cli_hostile")
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", "/untrusted")
	t.Setenv("WECOM_CLI_ACCESS_TOKEN", "must-not-leak")
	seen := filepath.Join(t.TempDir(), "seen")
	command, calls := fakeCLI(t, fmt.Sprintf(`
[ "$LARKSUITE_CLI_APP_ID" = "cli_app" ] || exit 21
[ "$LARKSUITE_CLI_TENANT_ACCESS_TOKEN" = "tok" ] || exit 22
[ "$LARKSUITE_CLI_BRAND" = "feishu" ] || exit 23
[ -z "${LARKSUITE_CLI_CONFIG_DIR:-}" ] || exit 24
[ -z "${WECOM_CLI_ACCESS_TOKEN:-}" ] || exit 25
[ "$HOME" != "%s" ] || exit 26
printf '%%s' "$HOME" > '%s'
printf '{"ok":true,"data":{"chats":[]}}'
`, realHome, seen))
	raw, err := command.Run(context.Background(), "cli_app", "the-secret", "im", "+chat-list")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var result envelope
	if json.Unmarshal(raw, &result) != nil || !result.OK || calls.Load() != 1 {
		t.Fatalf("result %s calls=%d", raw, calls.Load())
	}
	used, err := os.ReadFile(seen)
	if err != nil || !strings.HasPrefix(string(used), command.Dir) {
		t.Fatalf("HOME %q is outside the scratch root %q: %v", used, command.Dir, err)
	}
	// The same app resolves to the same scratch HOME on every call.
	again, err := command.home("cli_app")
	if err != nil || again != string(used) {
		t.Fatalf("home %q then %q: %v", used, again, err)
	}
	if entries, _ := os.ReadDir(realHome); len(entries) != 0 {
		t.Fatalf("the real HOME was written: %v", entries)
	}
	if info, err := os.Stat(string(used)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("scratch HOME mode %v: %v", info, err)
	}
}

func TestSendKeepsContentOutOfTheProcessList(t *testing.T) {
	for _, target := range []string{"oc_group", "ou_user"} {
		argsFile, stdinFile := filepath.Join(t.TempDir(), "args"), filepath.Join(t.TempDir(), "stdin")
		command, _ := fakeCLI(t, fmt.Sprintf(`
printf '%%s\n' "$@" > '%s'
cat > '%s'
printf '{"ok":true,"data":{"message_id":"om_1"}}'
`, argsFile, stdinFile))
		text := "### 标题\n正文 ![图](https://example.com/a.png)"
		if err := command.Send(context.Background(), "cli_app", "the-secret", target, text); err != nil {
			t.Fatalf("send to %s: %v", target, err)
		}
		args, _ := os.ReadFile(argsFile)
		want := "im\n+messages-send\n--as\nbot\n"
		if strings.HasPrefix(target, "ou_") {
			want += "--user-id\n"
		} else {
			want += "--chat-id\n"
		}
		if string(args) != want+target+"\n--markdown\n-\n--format\njson\n" {
			t.Fatalf("args %q", args)
		}
		// Image syntax would make the CLI fetch the URL; it is downgraded.
		if got, _ := os.ReadFile(stdinFile); string(got) != "### 标题\n正文 [图](https://example.com/a.png)" {
			t.Fatalf("stdin %q", got)
		}
	}
}

func TestSendRequiresFeishuConfirmation(t *testing.T) {
	for _, stdout := range []string{`{"ok":false,"error":{"code":230002}}`, `not json`} {
		command, _ := fakeCLI(t, "printf '%s' '"+stdout+"'\n")
		if err := command.Send(context.Background(), "cli_app", "the-secret", "oc_group", "hi"); err == nil {
			t.Fatalf("stdout %q accepted", stdout)
		}
	}
}

func TestWarningsOnStderrAreNotFailures(t *testing.T) {
	command, _ := fakeCLI(t, "echo 'warning: bot_strip_p2p: stripped' >&2\nprintf '{\"ok\":true}'\n")
	raw, err := command.Run(context.Background(), "cli_app", "the-secret", "im", "+chat-list")
	if err != nil || !strings.Contains(string(raw), `"ok":true`) {
		t.Fatalf("raw %q err=%v", raw, err)
	}
}

func TestFailuresAreClassifiedFromTheLastStderrEnvelope(t *testing.T) {
	cases := []struct {
		name    string
		stderr  string
		exit    int
		code    int
		kind    string
		class   string
		message string
	}{
		{"missing scope", `{"ok":false,"error":{"type":"authorization","subtype":"missing_scope","code":99991679,"missing_scopes":["im:message"]}}`, 3, 99991679, "authorization", ReasonAuthorization, "缺少所需权限"},
		{"bot not in chat", `{"ok":false,"error":{"type":"api","code":230002,"message":"The bot can not be outside the group."}}`, 1, 230002, "api", ReasonUnavailable, "接收会话当前不可用"},
		{"bad app secret", `{"ok":false,"error":{"type":"config","subtype":"invalid_client","code":99991661}}`, 3, 99991661, "config", ReasonAuthorization, "App ID 或 App Secret 不正确"},
		{"bot ability off", `{"ok":false,"error":{"code":230006}}`, 1, 230006, "", ReasonAuthorization, "机器人能力"},
		{"unclassified code", `{"ok":false,"error":{"code":230020,"message":"frequency"}}`, 1, 230020, "", "", "请求失败"},
		{"log lines before envelope", "[event] consuming as cli_app\n[event] ready event_key=x\n{\n  \"ok\": false,\n  \"identity\": \"bot\",\n  \"error\": {\n    \"type\": \"authentication\",\n    \"subtype\": \"token_missing\",\n    \"message\": \"no access token\"\n  }\n}\n", 3, 0, "authentication", ReasonAuthorization, "凭据失效"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			command, calls := fakeCLI(t, fmt.Sprintf("cat >&2 <<'EOF'\n%s\nEOF\nexit %d\n", c.stderr, c.exit))
			_, err := command.Run(context.Background(), "cli_app", "the-secret", "im", "+chat-list")
			var le *Error
			if !errors.As(err, &le) || le.Code != c.code || le.Kind != c.kind || le.Class != c.class || !strings.Contains(err.Error(), c.message) {
				t.Fatalf("err=%v (%+v)", err, le)
			}
			// Only a rejected token earns a second attempt.
			if calls.Load() != 1 {
				t.Fatalf("token requests=%d", calls.Load())
			}
		})
	}
}

func TestFailuresWithoutEnvelopeStayGeneric(t *testing.T) {
	command, _ := fakeCLI(t, "echo 'boom' >&2\nexit 7\n")
	_, err := command.Run(context.Background(), "cli_app", "the-secret", "im", "+chat-list")
	var le *Error
	if err == nil || errors.As(err, &le) || strings.Contains(err.Error(), "boom") {
		t.Fatalf("err=%v", err)
	}
}

func TestRejectedTokenIsRetriedOnce(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "attempts")
	command, calls := fakeCLI(t, fmt.Sprintf(`
echo x >> '%s'
if [ "$(wc -l < '%s' | tr -d ' ')" = "1" ]; then printf '{"ok":false,"error":{"code":99991663}}' >&2; exit 3; fi
printf '{"ok":true}'
`, marker, marker))
	if _, err := command.Run(context.Background(), "cli_app", "the-secret", "im", "+chat-list"); err != nil {
		t.Fatalf("run: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("token requests=%d", calls.Load())
	}
}

func TestMissingBinaryIsReportedAsNotInstalled(t *testing.T) {
	command, calls := fakeCLI(t, "exit 0\n")
	command.Binary = filepath.Join(t.TempDir(), "absent")
	_, err := command.Run(context.Background(), "cli_app", "the-secret", "im", "+chat-list")
	// No credential leaves the platform for a binary that cannot run.
	if err == nil || !strings.Contains(err.Error(), "未安装 lark-cli") || calls.Load() != 0 {
		t.Fatalf("err=%v token requests=%d", err, calls.Load())
	}
}

func TestTokenFailureIsActionableAndHidesTheResponse(t *testing.T) {
	// Both shapes were observed against the real endpoint: 10003 for a malformed
	// app id, 10014 when the app exists but the secret is wrong.
	for _, code := range []int{10003, 10014} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"code":` + strconv.Itoa(code) + `,"msg":"invalid param app_secret=the-secret"}`))
		}))
		command := &Command{HTTP: server.Client(), AuthURL: server.URL}
		_, err := command.Token(context.Background(), "cli_app", "wrong")
		server.Close()
		var le *Error
		if !errors.As(err, &le) || le.Code != code || le.Class != ReasonAuthorization || !strings.Contains(err.Error(), "App ID 或 App Secret 不正确") || strings.Contains(err.Error(), "the-secret") {
			t.Fatalf("code %d: err=%v", code, err)
		}
	}
}

func TestTokenRequestNeverFollowsARedirect(t *testing.T) {
	forwarded := &atomic.Int32{}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { forwarded.Add(1) }))
	defer other.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	// The no-redirect policy belongs to the client New() builds.
	command := New()
	command.AuthURL = server.URL
	if _, err := command.Token(context.Background(), "cli_app", "the-secret"); err == nil {
		t.Fatal("redirected request succeeded")
	}
	if forwarded.Load() != 0 {
		t.Fatalf("the secret was forwarded %d time(s)", forwarded.Load())
	}
}

func TestSendArgsAndSendable(t *testing.T) {
	if got := SendArgs("ou_x"); strings.Join(got, " ") != "im +messages-send --as bot --user-id ou_x --markdown - --format json" {
		t.Fatalf("direct message args %q", got)
	}
	if got := SendArgs("oc_x"); strings.Join(got, " ") != "im +messages-send --as bot --chat-id oc_x --markdown - --format json" {
		t.Fatalf("group args %q", got)
	}
	text := "![a](https://x/y.png) ![b](https://x/z.png \"title\") ![c][ref] [link](https://x) `![d](https://x)` ![e](img_key)"
	// Every inline image is downgraded; links and reference-style images pass.
	want := "[a](https://x/y.png) [b](https://x/z.png) ![c][ref] [link](https://x) `[d](https://x)` [e](img_key)"
	if got := Sendable(text); got != want {
		t.Fatalf("Sendable:\n got %q\nwant %q", got, want)
	}
}
