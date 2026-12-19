package botinteraction

import (
	"agentflow/internal/domain"
	"agentflow/internal/larkcli"
	"agentflow/internal/repo"
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// feishuEvent mirrors one NDJSON line of `lark-cli event consume
// im.message.receive_v1`. Content arrives as human-readable text.
type feishuEvent struct {
	Type        string          `json:"type"`
	ChatID      string          `json:"chat_id"`
	ChatType    string          `json:"chat_type"`
	Content     string          `json:"content"`
	MessageID   string          `json:"message_id"`
	MessageType string          `json:"message_type"`
	SenderID    string          `json:"sender_id"`
	SenderType  string          `json:"sender_type"`
	Mentions    []feishuMention `json:"mentions"`
}

type feishuMention struct {
	ID   string `json:"id"`
	Key  string `json:"key"`
	Name string `json:"name"`
}

const unsupportedFeishuMessage = "[不支持的消息类型，请发送文字]"

// feishuReceiptDelay is how long a model turn may run before the user gets a
// receipt. Without streaming a receipt is a separate message, so quick turns
// and built-in replies never send one.
var feishuReceiptDelay = 5 * time.Second

func isSpace(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }

// stripFeishuMentions drops the leading @-mentions that address the bot. The
// raw placeholder ("@_user_1") and the display name lark-cli resolves it to
// are both accepted; display names may contain spaces.
func stripFeishuMentions(text string, mentions []feishuMention) string {
	var tokens []string
	for _, m := range mentions {
		if m.Key != "" {
			tokens = append(tokens, m.Key)
		}
		if m.Name != "" {
			tokens = append(tokens, "@"+m.Name)
		}
	}
	for {
		text = strings.TrimSpace(text)
		stripped := false
		for _, token := range tokens {
			if strings.HasPrefix(text, token) && (len(text) == len(token) || isSpace(text[len(token)])) {
				text, stripped = text[len(token):], true
				break
			}
		}
		if !stripped {
			return text
		}
	}
}

func normalizeFeishuIncoming(bot domain.NotificationBot, ev feishuEvent) (domain.BotInteraction, string, string, bool) {
	// Only people trigger work; the bot's own messages come back as events too.
	if ev.Type != larkcli.EventKey || ev.MessageID == "" || ev.SenderID == "" || ev.SenderType != "user" {
		return domain.BotInteraction{}, "", "", false
	}
	// A direct message is keyed by the sender's open id, which is also how the
	// bot addresses that recipient; groups are keyed by chat id.
	kind, chat := "single", ev.SenderID
	if ev.ChatType == "group" {
		kind, chat = "group", ev.ChatID
	} else if ev.ChatType != "p2p" {
		return domain.BotInteraction{}, "", "", false
	}
	if chat == "" || len(chat) > 191 || len(ev.SenderID) > 191 {
		return domain.BotInteraction{}, "", "", false
	}
	text := ev.Content
	if kind == "group" {
		text = stripFeishuMentions(text, ev.Mentions)
	}
	// Rich text is already rendered to readable text; anything else has the
	// model guess from a placeholder, so the sender is told instead.
	if ev.MessageType != "text" && ev.MessageType != "post" {
		text = unsupportedFeishuMessage
	}
	text = domain.NotificationText(text, 16000)
	if strings.TrimSpace(text) == "" {
		return domain.BotInteraction{}, "", "", false
	}
	return domain.BotInteraction{ID: repo.BotMessageID(bot.BotID, ev.MessageID), BotID: bot.ID, SenderID: ev.SenderID, Content: text}, kind, chat, true
}

// feishuConn is the Feishu transport for conversations: inbound messages come
// from a long-lived lark-cli event stream, replies go out as one-shot lark-cli
// sends. Feishu has no reply streaming here, so a stream request falls back to
// a plain send and a slow turn is announced by a separate receipt.
type feishuConn struct {
	command *larkcli.Command
	appID   string
	secret  string
	events  *larkcli.Event
}

func (c *feishuConn) closed() <-chan struct{} { return c.events.Done() }
func (c *feishuConn) streamState(string) *responseStream {
	return &responseStream{}
}

// streamWithState only reports that streaming is unavailable: process() then
// falls back to a plain send, which is the only way a final reply leaves on
// this transport.
func (c *feishuConn) streamWithState(context.Context, domain.BotInteraction, string, bool, *responseStream) error {
	return errorsStreamUnavailable
}
func (c *feishuConn) stream(_ context.Context, item domain.BotInteraction, content string, finish bool) error {
	return c.streamWithState(nil, item, content, finish, nil)
}

// progressTurn sends a receipt once a turn has run for a while. stop waits for
// an in-flight receipt so it can never land after the final reply.
func (c *feishuConn) progressTurn(ctx context.Context, _ domain.BotInteraction, chatID string) (context.Context, func()) {
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		timer := time.NewTimer(feishuReceiptDelay)
		defer timer.Stop()
		select {
		case <-done:
		case <-ctx.Done():
		case <-timer.C:
			_ = c.send(ctx, chatID, "已收到，正在处理…")
		}
	}()
	return ctx, func() { close(done); <-stopped }
}

func (c *feishuConn) send(ctx context.Context, chatID, text string) error {
	if err := c.command.Send(ctx, c.appID, c.secret, chatID, text); err != nil {
		var le *larkcli.Error
		if errors.As(err, &le) {
			return &ReplyError{Code: le.Code, Message: le.Error()}
		}
		return err
	}
	return nil
}

// Interactive cards are a WeCom feature; the notification service never
// queues one for a Feishu bot.
func (c *feishuConn) sendCard(context.Context, string, map[string]any) error {
	return errors.New("飞书通道不支持交互卡片")
}
func (c *feishuConn) updateActionCard(context.Context, domain.BotInteraction, string, bool) error {
	return nil
}
func (c *feishuConn) forget(string) {}
func (c *feishuConn) close()        { c.events.Close() }

// read decodes events until the stream ends.
func (c *feishuConn) read(onEvent func(feishuEvent)) {
	reader := bufio.NewReader(c.events.Stdout)
	for {
		line, err := reader.ReadString('\n')
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "{") {
			var ev feishuEvent
			if json.Unmarshal([]byte(trimmed), &ev) == nil {
				onEvent(ev)
			}
		}
		if err != nil {
			return
		}
	}
}

// reconnectDetail surfaces why a Feishu stream could not start, such as a
// missing scope or lark-cli not being installed; other transports keep the
// generic message.
func reconnectDetail(bot domain.NotificationBot, err error) string {
	if bot.ChannelKind() != domain.BotChannelFeishu || err == nil {
		return "连接中断，正在重连"
	}
	return domain.NotificationText(err.Error(), 200)
}

// feishuDial opens the event stream and returns once it is live.
func feishuDial(ctx context.Context, command *larkcli.Command, bot domain.NotificationBot, secret string, onEvent func(feishuEvent)) (*feishuConn, error) {
	if command == nil {
		return nil, errors.New("飞书通道未初始化")
	}
	stream, err := command.Consume(ctx, bot.BotID, secret, larkcli.EventKey)
	if err != nil {
		return nil, err
	}
	c := &feishuConn{command: command, appID: bot.BotID, secret: secret, events: stream}
	go c.read(onEvent)
	return c, nil
}
