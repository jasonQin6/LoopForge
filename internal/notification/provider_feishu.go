package notification

import (
	"agentflow/internal/domain"
	"agentflow/internal/larkcli"
	"context"
	"encoding/json"
	"errors"
)

// FeishuProvider mirrors CLIProvider: the official lark-cli binary owns
// service discovery and message encoding; token minting and environment
// isolation live in internal/larkcli.
type FeishuProvider struct {
	Command *larkcli.Command
}

func NewFeishuProvider() *FeishuProvider {
	return &FeishuProvider{Command: larkcli.New()}
}

// feishuSingleChatName labels an event-derived direct message for the session
// list; the receive event carries no display name for the sender.
func feishuSingleChatName(senderID string) string {
	if len(senderID) > 8 {
		senderID = senderID[len(senderID)-8:]
	}
	return "单聊 …" + senderID
}

func (p *FeishuProvider) Sessions(ctx context.Context, appID, secret string) ([]domain.BotChat, error) {
	// Bot identity cannot list direct chats; those targets come from the
	// conversations the bot has actually received (Service.Sessions merges them).
	raw, err := p.Command.Run(ctx, appID, secret, "im", "+chat-list", "--as", "bot", "--types", "group", "--sort", "active_time", "--page-size", "100", "--page-all", "--page-limit", "50", "--format", "json")
	if err != nil {
		return nil, err
	}
	var rsp struct {
		Data struct {
			Chats []struct {
				ID     string `json:"chat_id"`
				Name   string `json:"name"`
				Status string `json:"chat_status"`
			} `json:"chats"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &rsp); err != nil {
		return nil, errors.New("飞书会话列表格式异常")
	}
	chats := make([]domain.BotChat, 0, len(rsp.Data.Chats))
	for _, c := range rsp.Data.Chats {
		if c.ID == "" || c.Status == "dissolved" || c.Status == "dissolved_save" {
			continue
		}
		chats = append(chats, domain.BotChat{ID: c.ID, Name: c.Name, Type: "group"})
	}
	return chats, nil
}

func (p *FeishuProvider) Send(ctx context.Context, appID, secret, target, content string) error {
	if len([]byte(content)) == 0 || len([]byte(content)) > 20480 {
		return errors.New("通知正文必须为 1 至 20480 字节")
	}
	return p.Command.Send(ctx, appID, secret, target, content)
}
