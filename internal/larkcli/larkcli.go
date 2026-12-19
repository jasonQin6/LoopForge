// Package larkcli runs the official Feishu lark-cli binary on behalf of the
// platform. The binary owns service discovery, message encoding and the event
// connection; this package only mints the tenant access token and injects it
// plus the app id through the environment.
//
// Every call runs with HOME pointed at a per-app scratch directory. That is the
// only isolation that holds: lark-cli resolves its config and event bus from
// HOME, and LARKSUITE_CLI_CONFIG_DIR does not redirect config.json writes.
package larkcli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	ReasonAuthorization = "authorization"
	ReasonUnavailable   = "unavailable"

	// EventKey is the message event the platform consumes.
	EventKey = "im.message.receive_v1"
)

// Error reports an upstream failure with a platform-written message, so
// Feishu's response text never reaches users or logs. Code is the OpenAPI code
// when one was reported; Kind and Sub are the CLI envelope's error type and
// subtype.
type Error struct {
	Code    int
	Kind    string
	Sub     string
	Message string
	Class   string
}

func (e *Error) Error() string {
	if e.Code == 0 {
		return "飞书：" + e.Message
	}
	return fmt.Sprintf("飞书错误 %d：%s", e.Code, e.Message)
}

// tokenRejected reports whether a code means the injected tenant token was
// refused, in which case a freshly minted one may still work.
func tokenRejected(code int) bool {
	return code == 99991663 || code == 99991664 || code == 99991668
}

func newError(code int, kind, sub string) *Error {
	e := &Error{Code: code, Kind: kind, Sub: sub, Message: "请求失败，请检查应用凭据或稍后重试"}
	switch {
	case code == 10003, code == 10014, code == 99991661:
		e.Message, e.Class = "App ID 或 App Secret 不正确，请重新填写", ReasonAuthorization
	case tokenRejected(code):
		e.Message, e.Class = "应用凭据或访问令牌失效，请重新验证", ReasonAuthorization
	case code == 99991679, code == 230027:
		e.Message, e.Class = "应用缺少所需权限，请到飞书开放平台开通并重新发布", ReasonAuthorization
	case code == 230006:
		e.Message, e.Class = "应用未启用机器人能力，请到飞书开放平台开启", ReasonAuthorization
	case code == 230002, code == 230013, code == 230018, code == 230029, code == 230034,
		code == 230035, code == 230038, code == 230053, code == 232009:
		e.Message, e.Class = "接收会话当前不可用，请确认机器人仍在会话中且未被屏蔽", ReasonUnavailable
	case kind == "authentication":
		e.Message, e.Class = "应用凭据失效或缺少接收消息的权限，请检查 App Secret 与应用权限", ReasonAuthorization
	case kind == "config":
		e.Message, e.Class = "应用未正确配置，请重新填写 App ID 和 App Secret", ReasonAuthorization
	case code == 0:
		e.Message = "飞书服务暂时不可用，请稍后重试"
	}
	return e
}

// envelope is lark-cli's JSON output contract: success goes to stdout with
// exit 0, failure goes to stderr with a non-zero exit.
type envelope struct {
	OK    bool `json:"ok"`
	Error *struct {
		Type    string `json:"type"`
		Subtype string `json:"subtype"`
		Code    int    `json:"code"`
	} `json:"error"`
}

// lastEnvelope decodes the last envelope in a stderr dump, which mixes plain
// log lines with envelopes in either compact or pretty-printed form.
func lastEnvelope(raw []byte) (envelope, bool) {
	var last envelope
	found := false
	for offset := 0; offset < len(raw); {
		line := raw[offset:]
		if i := bytes.IndexByte(line, '\n'); i >= 0 {
			line = line[:i]
		}
		if len(line) > 0 && line[0] == '{' {
			rest := bytes.NewReader(raw[offset:])
			var probe map[string]json.RawMessage
			var env envelope
			if json.NewDecoder(rest).Decode(&probe) == nil && probe["ok"] != nil {
				_ = json.NewDecoder(bytes.NewReader(raw[offset:])).Decode(&env)
				last, found = env, true
			}
		}
		offset += len(line) + 1
	}
	return last, found
}

// tailBuffer keeps the last limit bytes so a long log cannot push the final
// error envelope out of reach.
type tailBuffer struct {
	data  []byte
	limit int
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.data = append(b.data, p...)
	if len(b.data) > b.limit {
		b.data = append(b.data[:0], b.data[len(b.data)-b.limit:]...)
	}
	return len(p), nil
}

type Command struct {
	HTTP   *http.Client
	Binary string
	// Dir roots the per-app scratch HOMEs. It defaults to the user's cache
	// directory, which is private to the service account and survives restarts.
	Dir     string
	AuthURL string
}

func New() *Command {
	return &Command{
		HTTP: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		// The npm launcher execs the real binary and does not forward
		// signals, so commands run in their own process group and are
		// terminated as a group.
		Binary:  "lark-cli",
		AuthURL: "https://open.feishu.cn/open-apis/auth/v3/tenant_access_token/internal",
	}
}

// Token mints a tenant access token for the app. lark-cli does not mint one
// from credentials passed by environment, so the platform supplies it.
func (c *Command) Token(ctx context.Context, appID, secret string) (string, error) {
	body, _ := json.Marshal(map[string]string{"app_id": appID, "app_secret": secret})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.AuthURL, bytes.NewReader(body))
	if err != nil {
		return "", errors.New("飞书鉴权请求创建失败")
	}
	req.Header.Set("Content-Type", "application/json")
	rsp, err := c.HTTP.Do(req)
	if err != nil {
		return "", errors.New("飞书鉴权网络请求失败")
	}
	defer rsp.Body.Close()
	if rsp.StatusCode != http.StatusOK {
		return "", errors.New("飞书鉴权服务暂不可用")
	}
	var result struct {
		Code              int    `json:"code"`
		TenantAccessToken string `json:"tenant_access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(rsp.Body, 1<<20)).Decode(&result); err != nil {
		return "", errors.New("飞书鉴权响应格式异常")
	}
	if result.Code != 0 {
		// The token endpoint reports 10003 (invalid param) for a malformed app id
		// and 10014 (app secret invalid) for a wrong secret; both are credential
		// problems the user fixes in the form.
		return "", newError(result.Code, "", "")
	}
	if result.TenantAccessToken == "" {
		return "", errors.New("飞书鉴权未返回令牌")
	}
	return result.TenantAccessToken, nil
}

// home is the per-app scratch HOME. It is stable across runs so the event bus
// a crashed platform left behind is found and stopped on the next start.
func (c *Command) home(appID string) (string, error) {
	sum := sha256.Sum256([]byte(appID))
	root := c.Dir
	if root == "" {
		var err error
		if root, err = os.UserCacheDir(); err != nil {
			root = os.TempDir()
		}
	}
	dir := filepath.Join(root, "loopforge-larkcli", hex.EncodeToString(sum[:8]))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", errors.New("通知临时目录不可用")
	}
	return dir, nil
}

// env builds the isolated lark-cli environment: a whitelist of host variables,
// the injected app id and tenant token, and the scratch HOME.
func env(appID, token, home string) []string {
	var out []string
	for _, name := range []string{"PATH", "TMPDIR", "LANG", "LC_ALL", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if value, ok := os.LookupEnv(name); ok {
			out = append(out, name+"="+value)
		}
	}
	return append(out,
		"HOME="+home,
		"LARKSUITE_CLI_APP_ID="+appID,
		"LARKSUITE_CLI_TENANT_ACCESS_TOKEN="+token,
		"LARKSUITE_CLI_BRAND=feishu",
		"LARKSUITE_CLI_NO_UPDATE_NOTIFIER=1",
		"LARKSUITE_CLI_NO_SKILLS_NOTIFIER=1",
	)
}

// commandFailure turns a failed CLI exit into an Error using the last envelope
// on stderr. Warnings on stderr never count as failures.
func commandFailure(cmd *exec.Cmd, runErr error, stderr []byte) error {
	if runErr == nil {
		return nil
	}
	// Pipes still held by a descendant do not change a successful exit.
	if errors.Is(runErr, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 0 {
		return nil
	}
	var exitErr *exec.ExitError
	if !errors.As(runErr, &exitErr) {
		return errors.New("飞书 CLI 无法执行")
	}
	if env, ok := lastEnvelope(stderr); ok && env.Error != nil {
		return newError(env.Error.Code, env.Error.Type, env.Error.Subtype)
	}
	return errors.New("飞书 CLI 调用失败")
}

func (c *Command) Run(ctx context.Context, appID, secret string, args ...string) (json.RawMessage, error) {
	return c.run(ctx, appID, secret, nil, args)
}

// RunStdin is Run with text piped to the CLI's stdin, which keeps message
// content out of the process list.
func (c *Command) RunStdin(ctx context.Context, appID, secret, stdin string, args ...string) (json.RawMessage, error) {
	return c.run(ctx, appID, secret, strings.NewReader(stdin), args)
}

// installed reports whether the lark-cli binary can be run, before any
// credential leaves the platform.
func (c *Command) installed() error {
	if _, err := exec.LookPath(c.Binary); err != nil {
		return errors.New("通知服务未安装 lark-cli，请联系管理员")
	}
	return nil
}

func (c *Command) run(ctx context.Context, appID, secret string, stdin io.Reader, args []string) (json.RawMessage, error) {
	if err := c.installed(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 50*time.Second)
	defer cancel()
	home, err := c.home(appID)
	if err != nil {
		return nil, err
	}
	for attempt := 0; ; attempt++ {
		token, err := c.Token(ctx, appID, secret)
		if err != nil {
			return nil, err
		}
		cmd := exec.CommandContext(ctx, c.Binary, args...)
		if err := newProcessGroup(cmd); err != nil {
			return nil, err
		}
		cmd.Env, cmd.Stdin, cmd.WaitDelay = env(appID, token, home), stdin, 5*time.Second
		var out bytes.Buffer
		var errOut tailBuffer
		errOut.limit = 16 << 10
		cmd.Stdout = &boundedWriter{Writer: &out}
		cmd.Stderr = &errOut
		runErr := cmd.Run()
		if ctx.Err() != nil {
			return nil, errors.New("飞书通知请求超时")
		}
		if errors.Is(runErr, exec.ErrNotFound) {
			return nil, errors.New("通知服务未安装 lark-cli，请联系管理员")
		}
		failure := commandFailure(cmd, runErr, errOut.data)
		if failure == nil {
			return out.Bytes(), nil
		}
		var le *Error
		if attempt == 0 && errors.As(failure, &le) && tokenRejected(le.Code) {
			continue
		}
		return nil, failure
	}
}

// boundedWriter caps a CLI response so a runaway stream cannot exhaust memory.
type boundedWriter struct{ io.Writer }

func (b *boundedWriter) Write(p []byte) (int, error) {
	if buffer, ok := b.Writer.(*bytes.Buffer); ok && buffer.Len()+len(p) > 2<<20 {
		return 0, errors.New("notification response too large")
	}
	return b.Writer.Write(p)
}

var inlineImage = regexp.MustCompile(`!\[([^\]]*)\]\(([^)\s]+)[^)]*\)`)

// Sendable prepares text for --markdown. The shortcut downloads remote images
// it finds in the text, and reports and replies can be model-generated, so
// image references are downgraded to links.
func Sendable(text string) string {
	return inlineImage.ReplaceAllString(text, "[$1]($2)")
}

// SendArgs targets a group chat by chat id (oc_) or a direct message by the
// recipient's open id (ou_).
func SendArgs(target string) []string {
	recipient := "--chat-id"
	if strings.HasPrefix(target, "ou_") {
		recipient = "--user-id"
	}
	return []string{"im", "+messages-send", "--as", "bot", recipient, target, "--markdown", "-", "--format", "json"}
}

// Send delivers markdown text as the bot and returns only after Feishu
// confirmed the message.
func (c *Command) Send(ctx context.Context, appID, secret, target, text string) error {
	raw, err := c.RunStdin(ctx, appID, secret, Sendable(text), SendArgs(target)...)
	if err != nil {
		return err
	}
	var result envelope
	if json.Unmarshal(raw, &result) != nil || !result.OK {
		return errors.New("飞书未确认发送成功")
	}
	return nil
}
