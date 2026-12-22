package wa

import (
	"context"
	"encoding/json"
	"fmt"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	waEvents "go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"wa-interface/internal/db"
)

func (s *Session) handle(raw any) {
	ctx := context.Background()
	m := s.m
	if !m.isCurrent(s) {
		return // replaced session still draining events
	}
	switch evt := raw.(type) {
	case *waEvents.PairSuccess:
		m.onPairSuccess(ctx, s, evt)
	case *waEvents.Connected:
		m.onConnected(ctx, s)
	case *waEvents.Disconnected:
		m.setStatus(ctx, s.NumberID, s.AccountID, StatusDisconnected, "connection lost, reconnecting", "number.disconnected")
	case *waEvents.LoggedOut:
		_ = m.db.ClearNumberDevice(ctx, s.NumberID)
		m.setStatus(ctx, s.NumberID, s.AccountID, StatusLoggedOut, "logged out from phone: "+evt.Reason.String(), "number.logged_out")
		go m.dropIf(s)
	case *waEvents.StreamReplaced:
		m.setStatus(ctx, s.NumberID, s.AccountID, StatusError, "session opened elsewhere with the same keys", "number.disconnected")
	case *waEvents.TemporaryBan:
		m.setStatus(ctx, s.NumberID, s.AccountID, StatusBanned, evt.String(), "number.banned")
	case *waEvents.ClientOutdated:
		m.setStatus(ctx, s.NumberID, s.AccountID, StatusError, "WhatsApp client version outdated: update whatsmeow and redeploy", "number.disconnected")
	case *waEvents.Message:
		m.onMessage(ctx, s, evt)
	case *waEvents.Receipt:
		m.onReceipt(ctx, s, evt)
	}
}

func (m *Manager) onPairSuccess(ctx context.Context, s *Session, evt *waEvents.PairSuccess) {
	s.endPairing()
	if err := m.db.SetNumberPaired(ctx, s.NumberID, evt.ID.String(), evt.ID.User); err != nil {
		m.log.Error("store pairing", "number", s.NumberID, "err", err)
		return
	}
	m.log.Info("number paired", "number", s.NumberID, "phone", evt.ID.User)
	_, _ = m.bus.Publish(ctx, s.AccountID, m.numberRef(ctx, s.NumberID), "number.paired", map[string]any{
		"phone": evt.ID.User, "business_name": evt.BusinessName, "platform": evt.Platform,
	})
}

func (m *Manager) onConnected(ctx context.Context, s *Session) {
	if s.Client.Store.ID == nil {
		return // connected for pairing only
	}
	_ = m.db.SetNumberPushName(ctx, s.NumberID, s.Client.Store.PushName)
	m.setStatus(ctx, s.NumberID, s.AccountID, StatusConnected, "", "number.connected")
}

// resolvePN maps a LID (privacy id) to the phone-number JID when WhatsApp told us the mapping.
func (m *Manager) resolvePN(ctx context.Context, s *Session, jid types.JID) (types.JID, bool) {
	jid = jid.ToNonAD()
	switch jid.Server {
	case types.DefaultUserServer:
		return jid, true
	case types.HiddenUserServer:
		if pn, err := s.Client.Store.LIDs.GetPNForLID(ctx, jid); err == nil && !pn.IsEmpty() {
			return pn.ToNonAD(), true
		}
	}
	return jid, false
}

func phoneOf(jid types.JID, ok bool) *string {
	if !ok || jid.Server != types.DefaultUserServer {
		return nil
	}
	return &jid.User
}

// normalizeChat returns the chat JID, preferring the phone-number form for direct chats
// so that a conversation is not split between its LID and phone forms.
func (m *Manager) normalizeChat(ctx context.Context, s *Session, src types.MessageSource) (types.JID, *string) {
	chat := src.Chat.ToNonAD()
	if src.IsGroup || chat.Server == types.GroupServer {
		return chat, nil
	}
	if chat.Server == types.HiddenUserServer {
		alt := src.SenderAlt
		if src.IsFromMe {
			alt = src.RecipientAlt
		}
		if !alt.IsEmpty() && alt.Server == types.DefaultUserServer {
			chat = alt.ToNonAD()
		} else {
			chat, _ = m.resolvePN(ctx, s, chat)
		}
	}
	return chat, phoneOf(chat, true)
}

func (m *Manager) normalizeSender(ctx context.Context, s *Session, src types.MessageSource) (types.JID, *string) {
	sender := src.Sender.ToNonAD()
	if src.IsFromMe && s.Client.Store.ID != nil {
		own := s.Client.Store.ID.ToNonAD()
		return own, &own.User
	}
	if sender.Server == types.HiddenUserServer && !src.SenderAlt.IsEmpty() && src.SenderAlt.Server == types.DefaultUserServer {
		pn := src.SenderAlt.ToNonAD()
		return pn, &pn.User
	}
	pn, ok := m.resolvePN(ctx, s, sender)
	return pn, phoneOf(pn, ok)
}

func (m *Manager) onMessage(ctx context.Context, s *Session, evt *waEvents.Message) {
	info := evt.Info
	msg := evt.Message
	if msg == nil || info.Chat.Server == types.BroadcastServer {
		return // status stories and broadcast lists are ignored
	}
	chat, chatPhone := m.normalizeChat(ctx, s, info.MessageSource)
	sender, senderPhone := m.normalizeSender(ctx, s, info.MessageSource)
	num := m.numberRef(ctx, s.NumberID)

	if pm := msg.GetProtocolMessage(); pm != nil {
		target := pm.GetKey().GetID()
		switch pm.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			_ = m.db.MarkMessageDeleted(ctx, s.NumberID, target)
			_, _ = m.bus.Publish(ctx, s.AccountID, num, "message.deleted", map[string]any{
				"id": target, "chat": chat.String(), "chat_phone": chatPhone, "from_me": info.IsFromMe, "timestamp": info.Timestamp})
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			if c := convert(pm.GetEditedMessage()); c != nil && c.text != nil {
				_ = m.db.MarkMessageEdited(ctx, s.NumberID, target, *c.text)
				_, _ = m.bus.Publish(ctx, s.AccountID, num, "message.edited", map[string]any{
					"id": target, "chat": chat.String(), "chat_phone": chatPhone, "text": *c.text, "from_me": info.IsFromMe, "timestamp": info.Timestamp})
			}
		}
		return
	}
	if r := msg.GetReactionMessage(); r != nil {
		_, _ = m.bus.Publish(ctx, s.AccountID, num, "message.reaction", map[string]any{
			"message_id": r.GetKey().GetID(), "emoji": r.GetText(), "removed": r.GetText() == "",
			"chat": chat.String(), "chat_phone": chatPhone, "from": sender.String(), "from_phone": senderPhone,
			"from_name": nonEmpty(info.PushName), "from_me": info.IsFromMe, "timestamp": info.Timestamp})
		return
	}
	c := convert(msg)
	if c == nil {
		return // internal or unsupported message (key distribution, app state, etc.)
	}
	if m.Intercept != nil && !info.IsFromMe && !info.IsGroup && senderPhone != nil && c.text != nil {
		if m.Intercept(ctx, Incoming{NumberID: s.NumberID, Phone: *senderPhone, Name: info.PushName, Text: *c.text}) {
			return
		}
	}
	raw, _ := proto.Marshal(msg)
	senderStr := sender.String()
	dbm := &db.Message{
		ID: info.ID, NumberID: s.NumberID, Chat: chat.String(), ChatPhone: chatPhone,
		From: &senderStr, FromPhone: senderPhone, FromMe: info.IsFromMe, IsGroup: info.IsGroup,
		Type: c.typ, Text: c.text, Media: c.media, ReplyTo: c.replyTo, Timestamp: info.Timestamp, Raw: raw,
		Status: "received", Source: "whatsapp",
	}
	if !info.IsFromMe {
		dbm.FromName = nonEmpty(info.PushName)
	} else {
		dbm.Status, dbm.Source = "sent", "phone"
	}
	if len(c.extra) > 0 {
		dbm.Extra, _ = json.Marshal(c.extra)
	}
	inserted, err := m.db.SaveMessage(ctx, dbm)
	if err != nil {
		m.log.Error("save message", "number", s.NumberID, "err", err)
		return
	}
	if !inserted {
		return
	}
	var chatName *string
	if !info.IsGroup && !info.IsFromMe {
		chatName = nonEmpty(info.PushName)
	}
	_ = m.db.TouchChat(ctx, s.NumberID, chat.String(), chatPhone, chatName, info.IsGroup, info.Timestamp, preview(c), !info.IsFromMe)
	if info.IsGroup && m.db.ChatNeedsName(ctx, s.NumberID, chat.String()) {
		go func() {
			gctx, cancel := context.WithTimeout(context.Background(), 15e9)
			defer cancel()
			if gi, err := s.Client.GetGroupInfo(gctx, chat); err == nil && gi.Name != "" {
				_ = m.db.SetChatName(gctx, s.NumberID, chat.String(), gi.Name)
			}
		}()
	}
	typ := "message.received"
	if info.IsFromMe {
		typ = "message.sent"
	}
	_, _ = m.bus.Publish(ctx, s.AccountID, num, typ, m.Decorate(dbm))
}

func (m *Manager) onReceipt(ctx context.Context, s *Session, evt *waEvents.Receipt) {
	var status string
	switch evt.Type {
	case types.ReceiptTypeDelivered:
		status = "delivered"
	case types.ReceiptTypeRead:
		status = "read"
	case types.ReceiptTypePlayed:
		status = "played"
	case types.ReceiptTypeReadSelf:
		chat, _ := m.normalizeChat(ctx, s, evt.MessageSource)
		_ = m.db.MarkChatRead(ctx, s.NumberID, chat.String())
		return
	default:
		return
	}
	changed, err := m.db.UpdateOutgoingStatus(ctx, s.NumberID, evt.MessageIDs, status)
	if err != nil || len(changed) == 0 {
		return
	}
	chat, chatPhone := m.normalizeChat(ctx, s, evt.MessageSource)
	by, byPhone := m.resolvePN(ctx, s, evt.Sender)
	_, _ = m.bus.Publish(ctx, s.AccountID, m.numberRef(ctx, s.NumberID), "message.status", map[string]any{
		"message_ids": changed, "status": status, "chat": chat.String(), "chat_phone": chatPhone,
		"by": by.String(), "by_phone": phoneOf(by, byPhone), "timestamp": evt.Timestamp})
}

// Decorate fills API-only fields (absolute media download URL).
func (m *Manager) Decorate(msg *db.Message) *db.Message {
	if msg.Media != nil {
		msg.Media.URL = fmt.Sprintf("%s/v1/numbers/%s/messages/%s/media", m.publicURL, msg.NumberID, msg.ID)
	}
	return msg
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func preview(c *converted) string {
	if c.text != nil && *c.text != "" {
		t := *c.text
		if len([]rune(t)) > 120 {
			t = string([]rune(t)[:120]) + "…"
		}
		return t
	}
	return "[" + c.typ + "]"
}
