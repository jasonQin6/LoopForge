package notification

import (
	"agentflow/internal/domain"
	"agentflow/internal/larkcli"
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

// feishuCLI backs a FeishuProvider with script as lark-cli and a local token
// endpoint, so no test reaches Feishu.
func feishuCLI(t *testing.T, script string) *FeishuProvider {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"tok"}`))
	}))
	t.Cleanup(server.Close)
	path := filepath.Join(t.TempDir(), "lark-cli")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return &FeishuProvider{Command: &larkcli.Command{HTTP: server.Client(), Binary: path, Dir: t.TempDir(), AuthURL: server.URL}}
}

func TestFeishuProviderSessionsListsLiveGroupsOnly(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args")
	provider := feishuCLI(t, fmt.Sprintf(`
printf '%%s\n' "$@" > '%s'
printf '%%s' '{"ok":true,"identity":"bot","data":{"chats":[{"chat_id":"oc_dev","name":"研发群","chat_mode":"group","chat_status":"normal"},{"chat_id":"oc_topic","name":"话题群","chat_mode":"topic","chat_status":"normal"},{"chat_id":"oc_gone","name":"已解散","chat_status":"dissolved"},{"chat_id":"oc_saved","name":"已归档","chat_status":"dissolved_save"},{"chat_id":"","name":"损坏的数据"}],"has_more":false},"meta":{"pagination":{"complete":true}}}'
`, argsFile))
	chats, err := provider.Sessions(context.Background(), "cli_app", "secret")
	if err != nil || len(chats) != 2 || chats[0] != (domain.BotChat{ID: "oc_dev", Name: "研发群", Type: "group"}) || chats[1].ID != "oc_topic" {
		t.Fatalf("chats %+v err=%v", chats, err)
	}
	// Bot identity cannot list direct chats, so only groups are requested.
	args, _ := os.ReadFile(argsFile)
	if !strings.HasPrefix(string(args), "im\n+chat-list\n--as\nbot\n--types\ngroup\n") {
		t.Fatalf("args %q", args)
	}
}

func TestFeishuProviderSendKeepsTheContentLimitAndConfirmsDelivery(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "sent")
	provider := feishuCLI(t, "touch '"+marker+"'\ncat > /dev/null\nprintf '{\"ok\":true,\"data\":{\"message_id\":\"om_1\"}}'\n")
	for _, content := range []string{"", strings.Repeat("字", 7000)} {
		if err := provider.Send(context.Background(), "cli_app", "secret", "oc_dev", content); err == nil {
			t.Fatalf("content of %d bytes accepted", len(content))
		}
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("an invalid message reached lark-cli")
	}
	if err := provider.Send(context.Background(), "cli_app", "secret", "oc_dev", "### 完成\n已合并"); err != nil {
		t.Fatalf("send: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("message was not handed to lark-cli: %v", err)
	}
}

func TestFeishuProviderSurfacesClassifiedFailures(t *testing.T) {
	provider := feishuCLI(t, "printf '%s' '{\"ok\":false,\"identity\":\"bot\",\"error\":{\"type\":\"api\",\"code\":230002,\"message\":\"The bot can not be outside the group.\"}}' >&2\nexit 1\n")
	_, err := provider.Sessions(context.Background(), "cli_app", "secret")
	var le *larkcli.Error
	if !errors.As(err, &le) || le.Class != larkcli.ReasonUnavailable || ProviderStatus(err) != "target_unavailable" || ProviderCode(err) != 230002 {
		t.Fatalf("err=%v (%+v)", err, le)
	}
	if strings.Contains(err.Error(), "outside the group") {
		t.Fatalf("upstream text leaked: %v", err)
	}
}

// feishuServiceFixture is serviceFixture with the bot on the Feishu channel
// and a fake Feishu transport beside the fake WeCom one.
func feishuServiceFixture(t *testing.T) (*Service, *fakeProvider, *fakeProvider, domain.NotificationBot) {
	t.Helper()
	svc, wecom, bot, _ := serviceFixture(t)
	bot.Type, bot.BotID = domain.BotChannelFeishu, "cli_app"
	if err := svc.Store.SaveNotificationBot(bot, ""); err != nil {
		t.Fatal(err)
	}
	feishu := &fakeProvider{chats: wecom.chats}
	svc.Feishu = feishu
	return svc, wecom, feishu, bot
}

func drain(t *testing.T, svc *Service) []domain.NotificationDelivery {
	t.Helper()
	for i := 0; i < 20; i++ {
		ok, err := svc.ProcessOne(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
	}
	items, err := svc.Store.NotificationDeliveries("p")
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func TestServiceSendsFeishuBotsThroughTheFeishuTransport(t *testing.T) {
	svc, wecom, feishu, _ := feishuServiceFixture(t)
	items := drain(t, svc)
	if wecom.sent != 0 || feishu.sent != 1 || items[0].Status != "sent" {
		t.Fatalf("wecom=%d feishu=%d items=%+v", wecom.sent, feishu.sent, items)
	}
}

func TestFeishuBotsNeverQueueWeComInteractiveCards(t *testing.T) {
	t.Run("wecom queues a card", func(t *testing.T) {
		svc, wecom, bot, _ := serviceFixture(t)
		bot.InteractionEnabled = true
		if err := svc.Store.SaveNotificationBot(bot, ""); err != nil {
			t.Fatal(err)
		}
		// No WeCom connection exists here, so the card is queued but never
		// delivered; the queued conversation proves the card path was taken.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, err := svc.ProcessOne(ctx); err != nil {
			t.Fatal(err)
		}
		conversations, err := svc.Store.BotConversations(bot.ID)
		if err != nil || wecom.sent != 0 || len(conversations) != 1 {
			t.Fatalf("wecom=%d conversations=%+v err=%v", wecom.sent, conversations, err)
		}
	})
	t.Run("feishu sends the message itself", func(t *testing.T) {
		svc, wecom, feishu, bot := feishuServiceFixture(t)
		bot.InteractionEnabled = true
		if err := svc.Store.SaveNotificationBot(bot, ""); err != nil {
			t.Fatal(err)
		}
		items := drain(t, svc)
		conversations, _ := svc.Store.BotConversations(bot.ID)
		if wecom.sent != 0 || feishu.sent != 1 || len(conversations) != 0 || items[0].Status != "sent" {
			t.Fatalf("wecom=%d feishu=%d conversations=%d items=%+v", wecom.sent, feishu.sent, len(conversations), items)
		}
	})
}

func TestFeishuDirectConversationsBecomeSendableTargets(t *testing.T) {
	svc, _, feishu, bot := feishuServiceFixture(t)
	for _, item := range []struct {
		id, sender, kind, chat string
	}{{"msg-1", "ou_sender", "single", "ou_sender"}, {"msg-2", "ou_other", "group", "oc_other"}} {
		if _, err := svc.Store.EnqueueBotInteraction(domain.BotInteraction{ID: item.id, BotID: bot.ID, SenderID: item.sender, Content: "你好"}, item.kind, item.chat); err != nil {
			t.Fatal(err)
		}
	}
	chats, err := svc.Sessions(context.Background(), bot)
	// Groups come from Feishu only; a direct chat is addressed by its sender.
	if err != nil || len(chats) != 2 {
		t.Fatalf("chats %+v err=%v", chats, err)
	}
	if direct := chats[1]; direct.ID != "ou_sender" || direct.Type != "single" || direct.Name != "单聊 …u_sender" || direct.LastMessageTime == "" {
		t.Fatalf("direct chat %+v", direct)
	}
	stored, _ := svc.Store.NotificationBot(bot.ID)
	if stored.Health != "ready" {
		t.Fatalf("health %q", stored.Health)
	}
	now := time.Now().UTC()
	direct := domain.NotificationDelivery{ID: "direct-1", ProjectID: bot.ProjectID, BotID: bot.ID, EventType: "succeeded", TargetID: "ou_sender", TargetType: "single", TargetName: "单聊", Content: "已完成", Status: "pending", CreatedAt: now, NextAttemptAt: now}
	if err = svc.Store.CreateNotificationDelivery(direct); err != nil {
		t.Fatal(err)
	}
	items := drain(t, svc)
	if feishu.sent != 2 || items[0].Status != "sent" || items[1].Status != "sent" {
		t.Fatalf("feishu=%d items=%+v", feishu.sent, items)
	}
}

func TestFeishuFailuresMapOntoDeliveryStatuses(t *testing.T) {
	cases := []struct {
		name string
		err  *larkcli.Error
		want string
	}{
		{"bot removed from chat", &larkcli.Error{Code: 230002, Class: larkcli.ReasonUnavailable, Message: "接收会话当前不可用"}, "target_unavailable"},
		{"missing scope", &larkcli.Error{Code: 99991679, Class: larkcli.ReasonAuthorization, Message: "应用缺少所需权限"}, "awaiting_authorization"},
		{"rate limited", &larkcli.Error{Code: 230020}, "pending"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			svc, wecom, feishu, _ := feishuServiceFixture(t)
			feishu.err = c.err
			items := drain(t, svc)
			// The transport already fails while listing chats, so nothing is sent.
			if wecom.sent != 0 || feishu.sent != 0 || items[0].Status != c.want || items[0].LastError != c.err.Error() {
				t.Fatalf("wecom=%d feishu=%d item=%+v", wecom.sent, feishu.sent, items[0])
			}
		})
	}
}

func TestFeishuSessionFailuresSetBotHealth(t *testing.T) {
	for _, c := range []struct {
		err  *larkcli.Error
		want string
	}{
		{&larkcli.Error{Code: 99991679, Class: larkcli.ReasonAuthorization}, "awaiting_authorization"},
		{&larkcli.Error{Code: 230020}, "error"},
	} {
		svc, _, feishu, bot := feishuServiceFixture(t)
		feishu.err = c.err
		if _, err := svc.Sessions(context.Background(), bot); err == nil {
			t.Fatal("session failure accepted")
		}
		stored, _ := svc.Store.NotificationBot(bot.ID)
		if stored.Health != c.want {
			t.Fatalf("health %q, want %q", stored.Health, c.want)
		}
	}
}

func TestProviderStatusKeepsWeComCodes(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{failure(850003), "awaiting_authorization"},
		{failure(853004), "awaiting_authorization"},
		{&ProviderError{Code: 404, Message: "x"}, "target_unavailable"},
		{&ProviderError{Code: 500, Message: "x"}, ""},
		{errors.New("plain"), ""},
		{&larkcli.Error{Code: 230013, Class: larkcli.ReasonUnavailable}, "target_unavailable"},
		{&larkcli.Error{Code: 230020}, ""},
	} {
		if got := ProviderStatus(c.err); got != c.want {
			t.Fatalf("%v: %q, want %q", c.err, got, c.want)
		}
	}
	if failure(850003).Error() != "企业微信错误 850003：消息使用权限已过期，请机器人创建者重新授权" {
		t.Fatalf("wecom wording changed: %v", failure(850003))
	}
}
