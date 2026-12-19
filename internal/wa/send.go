package wa

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"wa-interface/internal/db"
)

var (
	ErrNotOnWhatsApp = errors.New("recipient is not on WhatsApp")
	ErrRateLimited   = errors.New("send rate limit reached for this number, retry later")
	ErrNoMedia       = errors.New("message has no downloadable media")
)

// InputError is a problem with what the caller sent (HTTP 400).
type InputError struct{ Msg string }

func (e *InputError) Error() string { return e.Msg }

func inputErr(format string, a ...any) error { return &InputError{Msg: fmt.Sprintf(format, a...)} }

type SendRequest struct {
	To       string         `json:"to"`
	Text     string         `json:"text,omitempty"`
	ReplyTo  string         `json:"reply_to,omitempty"`
	Media    *MediaInput    `json:"media,omitempty"`
	Location *LocationInput `json:"location,omitempty"`
	Reaction *ReactionInput `json:"reaction,omitempty"`
}

type MediaInput struct {
	Type     string `json:"type,omitempty"` // image | video | audio | document | sticker (inferred from mime type if empty)
	URL      string `json:"url,omitempty"`
	Base64   string `json:"base64,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	FileName string `json:"file_name,omitempty"`
	Voice    bool   `json:"voice,omitempty"` // send audio as a voice note (needs audio/ogg; codecs=opus)
}

type LocationInput struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
	Name      string  `json:"name,omitempty"`
	Address   string  `json:"address,omitempty"`
}

type ReactionInput struct {
	MessageID string `json:"message_id"`
	Emoji     string `json:"emoji"` // empty string removes the reaction
}

type cachedRecipient struct {
	jid types.JID
	at  time.Time
}

func digitsOnly(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ResolveRecipient accepts a phone number in any format ("+237 6 99 ..."), or a JID (…@s.whatsapp.net, …@g.us).
func (m *Manager) ResolveRecipient(ctx context.Context, s *Session, to string) (types.JID, error) {
	to = strings.TrimSpace(to)
	if to == "" {
		return types.JID{}, inputErr("'to' is required: a phone number in international format or a chat id")
	}
	if strings.Contains(to, "@") {
		jid, err := types.ParseJID(to)
		if err != nil {
			return types.JID{}, inputErr("invalid chat id %q", to)
		}
		return jid.ToNonAD(), nil
	}
	digits := digitsOnly(to)
	if len(digits) < 7 || len(digits) > 15 {
		return types.JID{}, inputErr("invalid phone number %q: use international format with country code, e.g. +237699000000", to)
	}
	key := s.NumberID + "|" + digits
	if v, ok := m.recipients.Load(key); ok {
		if c := v.(cachedRecipient); time.Since(c.at) < 24*time.Hour {
			return c.jid, nil
		}
	}
	resp, err := s.Client.IsOnWhatsApp(ctx, []string{"+" + digits})
	if err != nil {
		return types.JID{}, fmt.Errorf("check recipient: %w", err)
	}
	if len(resp) == 0 || !resp[0].IsIn {
		return types.JID{}, ErrNotOnWhatsApp
	}
	jid := resp[0].JID.ToNonAD()
	m.recipients.Store(key, cachedRecipient{jid: jid, at: time.Now()})
	return jid, nil
}

func (s *Session) ownJID() types.JID {
	if s.Client.Store.ID == nil {
		return types.JID{}
	}
	return s.Client.Store.ID.ToNonAD()
}

func (m *Manager) quoteContext(ctx context.Context, s *Session, chat types.JID, replyTo string) *waE2E.ContextInfo {
	if replyTo == "" {
		return nil
	}
	ci := &waE2E.ContextInfo{StanzaID: proto.String(replyTo), Participant: proto.String(chat.String())}
	if q, err := m.db.GetMessage(ctx, s.NumberID, replyTo, true); err == nil {
		if q.FromMe {
			ci.Participant = proto.String(s.ownJID().String())
		} else if q.From != nil {
			ci.Participant = q.From
		}
		if len(q.Raw) > 0 {
			qm := &waE2E.Message{}
			if proto.Unmarshal(q.Raw, qm) == nil {
				ci.QuotedMessage = qm
			}
		}
	}
	return ci
}

// Send sends a message and returns it as stored.
func (m *Manager) Send(ctx context.Context, numberID string, req *SendRequest) (*db.Message, error) {
	s, err := m.Session(numberID)
	if err != nil {
		return nil, err
	}
	if req.Text == "" && req.Media == nil && req.Location == nil && req.Reaction == nil {
		return nil, inputErr("nothing to send: give text, media, location or reaction")
	}
	chat, err := m.ResolveRecipient(ctx, s, req.To)
	if err != nil {
		return nil, err
	}
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := s.limiter.Wait(waitCtx); err != nil {
		return nil, ErrRateLimited
	}

	out := &db.Message{NumberID: numberID, Chat: chat.String(), FromMe: true, IsGroup: chat.Server == types.GroupServer,
		Status: "sent", Source: "api"}
	if chat.Server == types.DefaultUserServer {
		out.ChatPhone = &chat.User
	}
	own := s.ownJID()
	ownStr := own.String()
	out.From, out.FromPhone = &ownStr, &own.User
	if req.ReplyTo != "" {
		out.ReplyTo = &req.ReplyTo
	}

	var msg *waE2E.Message
	switch {
	case req.Reaction != nil:
		if req.Reaction.MessageID == "" {
			return nil, inputErr("reaction.message_id is required")
		}
		sender := chat
		if t, err := m.db.GetMessage(ctx, numberID, req.Reaction.MessageID, false); err == nil {
			if t.FromMe {
				sender = own
			} else if t.From != nil {
				if j, err := types.ParseJID(*t.From); err == nil {
					sender = j
				}
			}
		}
		msg = s.Client.BuildReaction(chat, sender, req.Reaction.MessageID, req.Reaction.Emoji)
		out.Type, out.Text = "reaction", &req.Reaction.Emoji
	case req.Media != nil:
		msg, err = m.buildMedia(ctx, s, chat, req, out)
		if err != nil {
			return nil, err
		}
	case req.Location != nil:
		l := req.Location
		msg = &waE2E.Message{LocationMessage: &waE2E.LocationMessage{
			DegreesLatitude: proto.Float64(l.Latitude), DegreesLongitude: proto.Float64(l.Longitude),
			Name: strPtr(l.Name), Address: strPtr(l.Address), ContextInfo: m.quoteContext(ctx, s, chat, req.ReplyTo)}}
		out.Type = "location"
	default:
		out.Type, out.Text = "text", &req.Text
		if ci := m.quoteContext(ctx, s, chat, req.ReplyTo); ci != nil {
			msg = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(req.Text), ContextInfo: ci}}
		} else {
			msg = &waE2E.Message{Conversation: proto.String(req.Text)}
		}
	}

	resp, err := s.Client.SendMessage(ctx, chat, msg)
	if err != nil {
		return nil, fmt.Errorf("whatsapp send failed: %w", err)
	}
	out.ID, out.Timestamp = resp.ID, resp.Timestamp
	if out.Type == "reaction" {
		return out, nil
	}
	out.Raw, _ = proto.Marshal(msg)
	if _, err := m.db.SaveMessage(ctx, out); err != nil {
		m.log.Error("save sent message", "number", numberID, "err", err)
	}
	prev := "[" + out.Type + "]"
	if out.Text != nil && *out.Text != "" {
		prev = *out.Text
	}
	_ = m.db.TouchChat(ctx, numberID, out.Chat, out.ChatPhone, nil, out.IsGroup, out.Timestamp, prev, false)
	m.Decorate(out)
	_, _ = m.bus.Publish(ctx, s.AccountID, m.numberRef(ctx, numberID), "message.sent", out)
	return out, nil
}

func (m *Manager) loadMedia(ctx context.Context, in *MediaInput) ([]byte, error) {
	if in.Base64 != "" {
		b64 := in.Base64
		if i := strings.Index(b64, ","); strings.HasPrefix(b64, "data:") && i > 0 {
			b64 = b64[i+1:]
		}
		data, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, inputErr("media.base64 is not valid base64")
		}
		return data, nil
	}
	if in.URL == "" {
		return nil, inputErr("media needs 'url' or 'base64'")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, in.URL, nil)
	if err != nil {
		return nil, inputErr("invalid media.url")
	}
	resp, err := m.http.Do(req)
	if err != nil {
		return nil, inputErr("could not download media.url: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, inputErr("media.url answered HTTP %d", resp.StatusCode)
	}
	if in.MimeType == "" {
		in.MimeType = strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, m.maxMedia+1))
	if err != nil {
		return nil, inputErr("could not read media.url: %v", err)
	}
	if int64(len(data)) > m.maxMedia {
		return nil, inputErr("media is larger than %d MB", m.maxMedia/1024/1024)
	}
	return data, nil
}

func (m *Manager) buildMedia(ctx context.Context, s *Session, chat types.JID, req *SendRequest, out *db.Message) (*waE2E.Message, error) {
	in := req.Media
	data, err := m.loadMedia(ctx, in)
	if err != nil {
		return nil, err
	}
	if in.MimeType == "" || in.MimeType == "application/octet-stream" {
		in.MimeType = http.DetectContentType(data)
	}
	if in.Voice && !strings.HasPrefix(in.MimeType, "audio/ogg") {
		in.MimeType = "audio/ogg; codecs=opus"
	}
	typ := in.Type
	if typ == "" {
		switch {
		case strings.HasPrefix(in.MimeType, "image/webp"):
			typ = "sticker"
		case strings.HasPrefix(in.MimeType, "image/"):
			typ = "image"
		case strings.HasPrefix(in.MimeType, "video/"):
			typ = "video"
		case strings.HasPrefix(in.MimeType, "audio/"):
			typ = "audio"
		default:
			typ = "document"
		}
	}
	mediaType := map[string]whatsmeow.MediaType{"image": whatsmeow.MediaImage, "sticker": whatsmeow.MediaImage,
		"video": whatsmeow.MediaVideo, "audio": whatsmeow.MediaAudio, "document": whatsmeow.MediaDocument}[typ]
	if mediaType == "" {
		return nil, inputErr("media.type must be image, video, audio, document or sticker")
	}
	up, err := s.Client.Upload(ctx, data, mediaType)
	if err != nil {
		return nil, fmt.Errorf("upload media to WhatsApp: %w", err)
	}
	ci := m.quoteContext(ctx, s, chat, req.ReplyTo)
	caption := strPtr(req.Text)
	size := uint64(len(data))
	out.Type, out.Text = typ, caption
	out.Media = &db.Media{MimeType: in.MimeType, Size: size, FileName: in.FileName, Voice: in.Voice}
	mime := proto.String(in.MimeType)
	switch typ {
	case "image":
		return &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: caption, Mimetype: mime, URL: &up.URL, DirectPath: &up.DirectPath,
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &size, ContextInfo: ci}}, nil
	case "sticker":
		return &waE2E.Message{StickerMessage: &waE2E.StickerMessage{Mimetype: mime, URL: &up.URL, DirectPath: &up.DirectPath,
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &size, ContextInfo: ci}}, nil
	case "video":
		return &waE2E.Message{VideoMessage: &waE2E.VideoMessage{Caption: caption, Mimetype: mime, URL: &up.URL, DirectPath: &up.DirectPath,
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &size, ContextInfo: ci}}, nil
	case "audio":
		return &waE2E.Message{AudioMessage: &waE2E.AudioMessage{Mimetype: mime, PTT: proto.Bool(in.Voice), URL: &up.URL, DirectPath: &up.DirectPath,
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &size, ContextInfo: ci}}, nil
	default:
		name := in.FileName
		if name == "" {
			name = "document"
		}
		return &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{Caption: caption, Mimetype: mime, FileName: proto.String(name), Title: proto.String(name),
			URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256,
			FileLength: &size, ContextInfo: ci}}, nil
	}
}

// Download fetches and decrypts the media of a stored message.
func (m *Manager) Download(ctx context.Context, numberID, messageID string) (data []byte, mime, fileName string, err error) {
	s, err := m.Session(numberID)
	if err != nil {
		return nil, "", "", err
	}
	stored, err := m.db.GetMessage(ctx, numberID, messageID, true)
	if err != nil {
		return nil, "", "", err
	}
	msg := &waE2E.Message{}
	if len(stored.Raw) == 0 || proto.Unmarshal(stored.Raw, msg) != nil {
		return nil, "", "", ErrNoMedia
	}
	var d whatsmeow.DownloadableMessage
	switch {
	case msg.GetImageMessage() != nil:
		d, mime = msg.GetImageMessage(), msg.GetImageMessage().GetMimetype()
	case msg.GetVideoMessage() != nil:
		d, mime = msg.GetVideoMessage(), msg.GetVideoMessage().GetMimetype()
	case msg.GetAudioMessage() != nil:
		d, mime = msg.GetAudioMessage(), msg.GetAudioMessage().GetMimetype()
	case msg.GetDocumentMessage() != nil:
		d, mime, fileName = msg.GetDocumentMessage(), msg.GetDocumentMessage().GetMimetype(), msg.GetDocumentMessage().GetFileName()
	case msg.GetStickerMessage() != nil:
		d, mime = msg.GetStickerMessage(), msg.GetStickerMessage().GetMimetype()
	default:
		return nil, "", "", ErrNoMedia
	}
	data, err = s.Client.Download(ctx, d)
	return data, mime, fileName, err
}

// MarkRead sends read receipts for unread incoming messages of a chat.
func (m *Manager) MarkRead(ctx context.Context, numberID, chatID string) (int, error) {
	s, err := m.Session(numberID)
	if err != nil {
		return 0, err
	}
	chat, err := types.ParseJID(chatID)
	if err != nil {
		chat, err = m.ResolveRecipient(ctx, s, chatID)
		if err != nil {
			return 0, err
		}
	}
	msgs, err := m.db.UnreadIncoming(ctx, numberID, chat.String())
	if err != nil {
		return 0, err
	}
	bySender := map[string][]types.MessageID{}
	for _, x := range msgs {
		sender := chat.String()
		if x.IsGroup && x.From != nil {
			sender = *x.From
		}
		bySender[sender] = append(bySender[sender], x.ID)
	}
	for sender, ids := range bySender {
		sj, _ := types.ParseJID(sender)
		if err := s.Client.MarkRead(ctx, ids, time.Now(), chat, sj); err != nil {
			return 0, fmt.Errorf("mark read: %w", err)
		}
	}
	return len(msgs), m.db.MarkChatRead(ctx, numberID, chat.String())
}

// Typing shows or hides the "typing…" / "recording audio…" indicator in a chat.
func (m *Manager) Typing(ctx context.Context, numberID, chatID string, on, audio bool) error {
	s, err := m.Session(numberID)
	if err != nil {
		return err
	}
	chat, err := m.ResolveRecipient(ctx, s, chatID)
	if err != nil {
		return err
	}
	state := types.ChatPresencePaused
	if on {
		state = types.ChatPresenceComposing
	}
	media := types.ChatPresenceMediaText
	if audio {
		media = types.ChatPresenceMediaAudio
	}
	return s.Client.SendChatPresence(ctx, chat, state, media)
}

type Contact struct {
	ID           string  `json:"id"`
	Phone        *string `json:"phone"`
	Name         string  `json:"name"`
	PushName     string  `json:"push_name,omitempty"`
	BusinessName string  `json:"business_name,omitempty"`
}

func (m *Manager) Contacts(ctx context.Context, numberID string) ([]*Contact, error) {
	s, err := m.Session(numberID)
	if err != nil {
		return nil, err
	}
	all, err := s.Client.Store.Contacts.GetAllContacts(ctx)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := []*Contact{}
	for jid, ci := range all {
		pn, ok := m.resolvePN(ctx, s, jid)
		if seen[pn.String()] {
			continue
		}
		seen[pn.String()] = true
		name := ci.FullName
		for _, alt := range []string{ci.FirstName, ci.BusinessName, ci.PushName} {
			if name == "" {
				name = alt
			}
		}
		out = append(out, &Contact{ID: pn.String(), Phone: phoneOf(pn, ok), Name: name, PushName: ci.PushName, BusinessName: ci.BusinessName})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

type CheckResult struct {
	Query      string  `json:"query"`
	OnWhatsApp bool    `json:"on_whatsapp"`
	ID         *string `json:"id"`
	Business   bool    `json:"business"`
}

func (m *Manager) Check(ctx context.Context, numberID string, phones []string) ([]*CheckResult, error) {
	s, err := m.Session(numberID)
	if err != nil {
		return nil, err
	}
	if len(phones) == 0 || len(phones) > 50 {
		return nil, inputErr("give between 1 and 50 phone numbers")
	}
	q := make([]string, 0, len(phones))
	for _, p := range phones {
		q = append(q, "+"+digitsOnly(p))
	}
	resp, err := s.Client.IsOnWhatsApp(ctx, q)
	if err != nil {
		return nil, err
	}
	out := []*CheckResult{}
	for _, r := range resp {
		cr := &CheckResult{Query: r.Query, OnWhatsApp: r.IsIn, Business: r.VerifiedName != nil}
		if r.IsIn {
			id := r.JID.ToNonAD().String()
			cr.ID = &id
		}
		out = append(out, cr)
	}
	return out, nil
}
