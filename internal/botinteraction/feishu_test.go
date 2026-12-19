package botinteraction

import (
	"agentflow/internal/domain"
	"agentflow/internal/larkcli"
	"agentflow/internal/repo"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// feishuCommand backs a Feishu transport with script as lark-cli and a local
// token endpoint, so no test reaches Feishu.
func feishuCommand(t *testing.T, script string) *larkcli.Command {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"tok"}`))
	}))
	t.Cleanup(server.Close)
	path := filepath.Join(t.TempDir(), "lark-cli")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return &larkcli.Command{HTTP: server.Client(), Binary: path, Dir: t.TempDir(), AuthURL: server.URL}
}

func TestNormalizeFeishuIncoming(t *testing.T) {
	bot := domain.NotificationBot{ID: "bot-1", BotID: "cli_app", Type: domain.BotChannelFeishu}
	botMention := feishuMention{ID: "ou_bot", Key: "@_user_1", Name: "Loop Bot"}
	someone := feishuMention{ID: "ou_zhang", Key: "@_user_2", Name: "张三"}
	base := feishuEvent{Type: larkcli.EventKey, ChatID: "oc_group", ChatType: "group", MessageType: "text", SenderID: "ou_user", SenderType: "user", MessageID: "om_1"}
	for _, c := range []struct {
		name   string
		mutate func(*feishuEvent)
		text   string
		kind   string
		chat   string
		ok     bool
	}{
		{"group message addresses the bot by placeholder", func(e *feishuEvent) {
			e.Content, e.Mentions = "@_user_1 帮我看看需求", []feishuMention{botMention}
		}, "帮我看看需求", "group", "oc_group", true},
		{"group message addresses the bot by display name with spaces", func(e *feishuEvent) {
			e.Content, e.Mentions = "@Loop Bot 帮我看看需求", []feishuMention{botMention}
		}, "帮我看看需求", "group", "oc_group", true},
		{"leading mentions are all dropped", func(e *feishuEvent) {
			e.Content, e.Mentions = "@张三 @Loop Bot 你好", []feishuMention{someone, botMention}
		}, "你好", "group", "oc_group", true},
		{"a mention inside the message is kept", func(e *feishuEvent) { e.Content, e.Mentions = "请 @张三 看一下", []feishuMention{someone} }, "请 @张三 看一下", "group", "oc_group", true},
		{"a look-alike name is not stripped", func(e *feishuEvent) { e.Content, e.Mentions = "@Loop Bot副本 你好", []feishuMention{botMention} }, "@Loop Bot副本 你好", "group", "oc_group", true},
		{"mention only", func(e *feishuEvent) { e.Content, e.Mentions = "@_user_1", []feishuMention{botMention} }, "", "", "", false},
		{"direct message is keyed by its sender", func(e *feishuEvent) { e.ChatType, e.ChatID, e.Content = "p2p", "oc_p2p", "你好" }, "你好", "single", "ou_user", true},
		{"direct message keeps a leading @", func(e *feishuEvent) {
			e.ChatType, e.Content, e.Mentions = "p2p", "@Loop Bot 你好", []feishuMention{botMention}
		}, "@Loop Bot 你好", "single", "ou_user", true},
		{"rich text is read as text", func(e *feishuEvent) { e.MessageType, e.Content = "post", "第一行\n第二行" }, "第一行\n第二行", "group", "oc_group", true},
		{"image asks for text instead of guessing", func(e *feishuEvent) { e.MessageType, e.Content = "image", "[图片]" }, unsupportedFeishuMessage, "group", "oc_group", true},
		{"card asks for text instead of guessing", func(e *feishuEvent) { e.MessageType, e.Content = "interactive", `{"elements":[]}` }, unsupportedFeishuMessage, "group", "oc_group", true},
		{"the bot's own message", func(e *feishuEvent) { e.SenderType = "bot" }, "", "", "", false},
		{"another event type", func(e *feishuEvent) { e.Type = "im.message.reaction.created_v1" }, "", "", "", false},
		{"unknown chat type", func(e *feishuEvent) { e.ChatType = "topic" }, "", "", "", false},
		{"missing message id", func(e *feishuEvent) { e.MessageID = "" }, "", "", "", false},
		{"missing sender", func(e *feishuEvent) { e.SenderID = "" }, "", "", "", false},
		{"missing chat", func(e *feishuEvent) { e.ChatID = "" }, "", "", "", false},
		{"oversized chat", func(e *feishuEvent) { e.ChatID = strings.Repeat("c", 192) }, "", "", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ev := base
			c.mutate(&ev)
			item, kind, chat, ok := normalizeFeishuIncoming(bot, ev)
			if !ok {
				if c.ok {
					t.Fatalf("event rejected: %+v", ev)
				}
				return
			}
			if item.Content != c.text || kind != c.kind || chat != c.chat || item.ID != repo.BotMessageID("cli_app", "om_1") || item.SenderID != "ou_user" || item.BotID != bot.ID {
				t.Fatalf("item %+v kind=%q chat=%q", item, kind, chat)
			}
		})
	}
}

func TestFeishuConnSendsFinalRepliesAsPlainMessages(t *testing.T) {
	conn := &feishuConn{}
	// process() streams a final reply and only sends when streaming is refused.
	if err := conn.stream(context.Background(), domain.BotInteraction{ID: "m"}, "回复", true); !errors.Is(err, errorsStreamUnavailable) {
		t.Fatalf("final stream err=%v", err)
	}
	if conn.streamState("m") == nil {
		t.Fatal("no stream state")
	}
	if err := conn.sendCard(context.Background(), "oc_1", map[string]any{}); err == nil {
		t.Fatal("Feishu accepted a WeCom template card")
	}
	if err := conn.updateActionCard(context.Background(), domain.BotInteraction{CardTaskID: "t"}, "结果", true); err != nil {
		t.Fatalf("card update err=%v", err)
	}
}

// recordingFeishuConn returns a transport whose lark-cli records each send as
// one line of "args" followed by the piped text.
func recordingFeishuConn(t *testing.T) (*feishuConn, string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "sends")
	return &feishuConn{command: feishuCommand(t, fmt.Sprintf(`
printf '%%s\n' "$@" >> '%s'
cat >> '%s'
printf '\n' >> '%s'
printf '{"ok":true,"data":{"message_id":"om_1"}}'
`, log, log, log)), appID: "cli_app", secret: "secret"}, log
}

func TestFeishuReceiptIsSentOnlyForSlowTurns(t *testing.T) {
	old := feishuReceiptDelay
	feishuReceiptDelay = 150 * time.Millisecond
	defer func() { feishuReceiptDelay = old }()

	t.Run("quick turn", func(t *testing.T) {
		conn, log := recordingFeishuConn(t)
		_, stop := conn.progressTurn(context.Background(), domain.BotInteraction{}, "oc_1")
		stop()
		if data, _ := os.ReadFile(log); len(data) != 0 {
			t.Fatalf("a quick turn sent %q", data)
		}
	})
	t.Run("slow turn", func(t *testing.T) {
		conn, log := recordingFeishuConn(t)
		_, stop := conn.progressTurn(context.Background(), domain.BotInteraction{}, "oc_1")
		defer stop()
		eventually(t, func() bool {
			data, _ := os.ReadFile(log)
			return strings.HasSuffix(string(data), "已收到，正在处理…\n")
		})
	})
	t.Run("a direct message is addressed by its sender", func(t *testing.T) {
		conn, log := recordingFeishuConn(t)
		_, stop := conn.progressTurn(context.Background(), domain.BotInteraction{}, "ou_user")
		defer stop()
		eventually(t, func() bool {
			data, _ := os.ReadFile(log)
			return strings.Contains(string(data), "--user-id\nou_user\n")
		})
	})
	t.Run("canceled turn", func(t *testing.T) {
		conn, log := recordingFeishuConn(t)
		ctx, cancel := context.WithCancel(context.Background())
		_, stop := conn.progressTurn(ctx, domain.BotInteraction{}, "oc_1")
		cancel()
		stop()
		if data, _ := os.ReadFile(log); len(data) != 0 {
			t.Fatalf("a canceled turn sent %q", data)
		}
	})
}

func TestFeishuSendReportsUpstreamFailuresAsReplyErrors(t *testing.T) {
	conn := &feishuConn{command: feishuCommand(t, "printf '%s' '{\"ok\":false,\"error\":{\"type\":\"api\",\"code\":230002,\"message\":\"The bot can not be outside the group.\"}}' >&2\nexit 1\n"), appID: "cli_app", secret: "secret"}
	err := conn.send(context.Background(), "oc_gone", "回复")
	var business *ReplyError
	if !errors.As(err, &business) || business.Code != 230002 || !strings.Contains(err.Error(), "接收会话当前不可用") || strings.Contains(err.Error(), "outside the group") {
		t.Fatalf("err=%v (%+v)", err, business)
	}
}

func TestReceiveFeishuEnqueuesEachMessageOnce(t *testing.T) {
	store, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	bot := domain.NotificationBot{ID: "bot-feishu", BotID: "cli_app", Type: domain.BotChannelFeishu, ProjectID: "p", OwnerID: 42, Enabled: true, InteractionEnabled: true}
	if err = store.SaveNotificationBot(bot, "secret"); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: store}
	direct := feishuEvent{Type: larkcli.EventKey, ChatType: "p2p", ChatID: "oc_p2p", Content: "你好", MessageID: "om_1", MessageType: "text", SenderID: "ou_user", SenderType: "user"}
	svc.receiveFeishu(bot, direct)
	svc.receiveFeishu(bot, direct)
	svc.receiveFeishu(bot, feishuEvent{Type: larkcli.EventKey, ChatType: "group", ChatID: "oc_group", Content: "@_user_1 /new", MessageID: "om_2", MessageType: "text", SenderID: "ou_user", SenderType: "user", Mentions: []feishuMention{{Key: "@_user_1", Name: "Loop Bot"}}})
	item, err := store.BotInteraction(repo.BotMessageID("cli_app", "om_1"))
	if err != nil || item.Content != "你好" || item.SenderID != "ou_user" || item.Status != "queued" {
		t.Fatalf("item %+v err=%v", item, err)
	}
	conversations, err := store.BotConversations(bot.ID)
	if err != nil || len(conversations) != 2 {
		t.Fatalf("conversations %+v err=%v", conversations, err)
	}
	group, _ := store.BotInteraction(repo.BotMessageID("cli_app", "om_2"))
	// Group commands work once the @-mention is removed.
	if group.Content != "/new" || group.Action != "" {
		t.Fatalf("group item %+v", group)
	}
}

func TestReconnectDetailNamesFeishuFailures(t *testing.T) {
	feishu := domain.NotificationBot{Type: domain.BotChannelFeishu}
	wecom := domain.NotificationBot{}
	scope := &larkcli.Error{Code: 99991679, Class: larkcli.ReasonAuthorization, Message: "应用缺少所需权限"}
	if got := reconnectDetail(feishu, scope); got != scope.Error() {
		t.Fatalf("feishu detail %q", got)
	}
	if got := reconnectDetail(feishu, errors.New("通知服务未安装 lark-cli，请联系管理员")); got != "通知服务未安装 lark-cli，请联系管理员" {
		t.Fatalf("feishu detail %q", got)
	}
	for _, bot := range []domain.NotificationBot{feishu, wecom} {
		if got := reconnectDetail(bot, nil); got != "连接中断，正在重连" {
			t.Fatalf("detail without an error %q", got)
		}
	}
	if got := reconnectDetail(wecom, scope); got != "连接中断，正在重连" {
		t.Fatalf("wecom detail %q", got)
	}
}

func TestFeishuDialReadsEventsUntilTheStreamEnds(t *testing.T) {
	command := feishuCommand(t, `
case "$2" in stop) exit 0;; esac
echo '[event] ready event_key=im.message.receive_v1' >&2
printf '%s\n' '{"type":"im.message.receive_v1","chat_id":"oc_1","chat_type":"group","content":"@Loop Bot 你好","message_id":"om_1","message_type":"text","sender_id":"ou_user","sender_type":"user","mentions":[{"id":"ou_bot","key":"@_user_1","name":"Loop Bot"}]}'
printf '%s\n' 'not json' '' '{"type":'
exit 0
`)
	bot := domain.NotificationBot{ID: "bot-1", BotID: "cli_app", Type: domain.BotChannelFeishu}
	events := make(chan feishuEvent, 4)
	conn, err := feishuDial(context.Background(), command, bot, "secret", func(ev feishuEvent) { events <- ev })
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(conn.close)
	select {
	case ev := <-events:
		if ev.ChatID != "oc_1" || ev.Mentions[0].Name != "Loop Bot" {
			t.Fatalf("event %+v", ev)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("event was not delivered")
	}
	select {
	case extra := <-events:
		t.Fatalf("unexpected event %+v", extra)
	case <-time.After(300 * time.Millisecond):
	}
	select {
	case <-conn.closed():
	case <-time.After(15 * time.Second):
		t.Fatal("the stream did not report its end")
	}
	conn.close()
}
