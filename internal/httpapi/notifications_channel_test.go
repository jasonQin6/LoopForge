package httpapi

import (
	"agentflow/internal/auth"
	"agentflow/internal/domain"
	"agentflow/internal/notification"
	"agentflow/internal/repo"
	"encoding/json"
	"github.com/gin-gonic/gin"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// channelFixture wires the notification handlers with fake transports for both
// channels and returns them with a request helper that acts as the project owner.
func channelFixture(t *testing.T) (*botAPIProvider, *botAPIProvider, func(method, path, body string) *httptest.ResponseRecorder) {
	t.Helper()
	t.Setenv("AGENTFLOW_ASSISTANT_MODELS", "public-model")
	t.Setenv("AGENTFLOW_AUTH_REQUIRED", "true")
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err = s.PutUser(domain.User{LoginName: "owner"}); err != nil {
		t.Fatal(err)
	}
	owner, _ := s.UserByLoginName("owner")
	if err = s.PutProject(domain.Project{ID: "channel-project", Name: "通道项目", OwnerID: owner.ID}); err != nil {
		t.Fatal(err)
	}
	d := &deps{repo: s, authClient: auth.NewClient(auth.Config{SessionSecret: "channel-test-secret"})}
	svc := notification.New(s)
	wecom, feishu := &botAPIProvider{}, &botAPIProvider{}
	svc.Provider, svc.Feishu = wecom, feishu
	h := &notificationHandlers{deps: d, service: svc}
	g := gin.New()
	g.POST("/bots", h.bots)
	g.PUT("/bots/:id", h.bot)
	g.GET("/bots/:id/sessions", h.sessions)
	g.POST("/bots/:id/test", h.test)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		token, err := d.authClient.SignUser(&auth.User{ID: owner.ID, LoginName: owner.LoginName, AuthTime: time.Now().UTC()})
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(&http.Cookie{Name: authCookieName, Value: token})
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, req)
		return rec
	}
	return wecom, feishu, request
}

func createBot(t *testing.T, request func(string, string, string) *httptest.ResponseRecorder, body string) domain.NotificationBot {
	t.Helper()
	rsp := request("POST", "/bots", body)
	var bot domain.NotificationBot
	if rsp.Code != 200 || json.Unmarshal(rsp.Body.Bytes(), &bot) != nil {
		t.Fatalf("create %s: %d %s", body, rsp.Code, rsp.Body.String())
	}
	return bot
}

func TestNotificationBotChannelType(t *testing.T) {
	_, _, request := channelFixture(t)

	t.Run("channel defaults to WeCom", func(t *testing.T) {
		bot := createBot(t, request, `{"projectId":"channel-project","name":"企微","botId":"wecom-bot","secret":"s","enabled":true}`)
		if bot.Type != domain.BotChannelWeCom || bot.ChannelKind() != domain.BotChannelWeCom {
			t.Fatalf("type %q", bot.Type)
		}
	})
	t.Run("Feishu bots are stored with their channel", func(t *testing.T) {
		bot := createBot(t, request, `{"projectId":"channel-project","name":"飞书","type":"feishu","botId":"cli_app","secret":"app-secret","enabled":true,"interactionEnabled":true}`)
		if bot.Type != domain.BotChannelFeishu || bot.BotID != "cli_app" {
			t.Fatalf("bot %+v", bot)
		}
	})
	t.Run("unknown channels are rejected", func(t *testing.T) {
		if rsp := request("POST", "/bots", `{"projectId":"channel-project","name":"x","type":"dingtalk","botId":"d","secret":"s"}`); rsp.Code != 400 || !strings.Contains(rsp.Body.String(), "不支持的通知通道类型") {
			t.Fatalf("%d %s", rsp.Code, rsp.Body.String())
		}
	})
	t.Run("validation names the channel's credential", func(t *testing.T) {
		if rsp := request("POST", "/bots", `{"projectId":"channel-project","name":"x","type":"feishu","secret":"s"}`); rsp.Code != 400 || !strings.Contains(rsp.Body.String(), "App ID") {
			t.Fatalf("%d %s", rsp.Code, rsp.Body.String())
		}
		if rsp := request("POST", "/bots", `{"projectId":"channel-project","name":"x","secret":"s"}`); rsp.Code != 400 || !strings.Contains(rsp.Body.String(), "Bot ID") {
			t.Fatalf("%d %s", rsp.Code, rsp.Body.String())
		}
	})
	t.Run("the channel cannot change afterwards", func(t *testing.T) {
		wecom := createBot(t, request, `{"projectId":"channel-project","name":"企微","botId":"wecom-bot","secret":"s","enabled":true}`)
		rsp := request("PUT", "/bots/"+wecom.ID, `{"projectId":"channel-project","name":"企微","type":"feishu","botId":"wecom-bot","enabled":true}`)
		if rsp.Code != 400 || !strings.Contains(rsp.Body.String(), "不可修改") {
			t.Fatalf("%d %s", rsp.Code, rsp.Body.String())
		}
	})
	t.Run("leaving the channel out keeps it", func(t *testing.T) {
		feishu := createBot(t, request, `{"projectId":"channel-project","name":"飞书","type":"feishu","botId":"cli_app","secret":"s","enabled":true}`)
		rsp := request("PUT", "/bots/"+feishu.ID, `{"projectId":"channel-project","name":"飞书通知","botId":"cli_app","enabled":true}`)
		var saved domain.NotificationBot
		if rsp.Code != 200 || json.Unmarshal(rsp.Body.Bytes(), &saved) != nil || saved.ChannelKind() != domain.BotChannelFeishu || saved.Name != "飞书通知" {
			t.Fatalf("%d %s", rsp.Code, rsp.Body.String())
		}
	})
}

func TestInteractiveBotUniquenessIsPerChannel(t *testing.T) {
	_, _, request := channelFixture(t)
	feishu := createBot(t, request, `{"projectId":"channel-project","name":"飞书 A","type":"feishu","botId":"shared-app","secret":"s","enabled":true,"interactionEnabled":true}`)
	rsp := request("POST", "/bots", `{"projectId":"channel-project","name":"飞书 B","type":"feishu","botId":"shared-app","secret":"s","enabled":true,"interactionEnabled":true}`)
	if rsp.Code != 409 || !strings.Contains(rsp.Body.String(), "飞书") {
		t.Fatalf("duplicate Feishu app: %d %s", rsp.Code, rsp.Body.String())
	}
	// The same external id on another channel is a different application.
	createBot(t, request, `{"projectId":"channel-project","name":"企微","botId":"shared-app","secret":"s","enabled":true,"interactionEnabled":true}`)
	rsp = request("PUT", "/bots/"+feishu.ID, `{"projectId":"channel-project","name":"飞书 A","botId":"shared-app","enabled":true,"interactionEnabled":true}`)
	if rsp.Code != 200 {
		t.Fatalf("resaving the original configuration: %d %s", rsp.Code, rsp.Body.String())
	}
}

func TestFeishuBotsUseTheFeishuTransportForTargetsAndTests(t *testing.T) {
	wecom, feishu, request := channelFixture(t)
	feishuBot := createBot(t, request, `{"projectId":"channel-project","name":"飞书","type":"feishu","botId":"cli_app","secret":"s","enabled":true}`)

	rsp := request("GET", "/bots/"+feishuBot.ID+"/sessions", "")
	var sessions struct {
		Sessions []domain.BotChat `json:"sessions"`
	}
	if rsp.Code != 200 || json.Unmarshal(rsp.Body.Bytes(), &sessions) != nil || len(sessions.Sessions) != 2 {
		t.Fatalf("sessions: %d %s", rsp.Code, rsp.Body.String())
	}

	rsp = request("PUT", "/bots/"+feishuBot.ID, `{"projectId":"channel-project","name":"飞书","botId":"cli_app","enabled":true,"targetId":"single"}`)
	var bound domain.NotificationBot
	if rsp.Code != 200 || json.Unmarshal(rsp.Body.Bytes(), &bound) != nil || bound.Target == nil || bound.Target.ID != "single" || bound.Target.Type != "single" || bound.Health != "ready" {
		t.Fatalf("bind target: %d %s", rsp.Code, rsp.Body.String())
	}

	rsp = request("POST", "/bots/"+feishuBot.ID+"/test", "")
	if rsp.Code != 200 || feishu.sent != 1 || wecom.sent != 0 {
		t.Fatalf("test: %d %s wecom=%d feishu=%d", rsp.Code, rsp.Body.String(), wecom.sent, feishu.sent)
	}
}
