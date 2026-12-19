package wa

import (
	"go.mau.fi/whatsmeow/proto/waE2E"

	"wa-interface/internal/db"
)

type converted struct {
	typ     string
	text    *string
	media   *db.Media
	extra   map[string]any
	replyTo *string
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// convert maps a WhatsApp message to the API's flat representation. It returns nil for
// messages that carry nothing a user would see.
func convert(msg *waE2E.Message) *converted {
	if msg == nil {
		return nil
	}
	c := &converted{}
	var ci *waE2E.ContextInfo
	switch {
	case msg.GetConversation() != "":
		c.typ, c.text = "text", strPtr(msg.GetConversation())
	case msg.GetExtendedTextMessage() != nil:
		et := msg.GetExtendedTextMessage()
		c.typ, c.text, ci = "text", strPtr(et.GetText()), et.GetContextInfo()
		if et.GetMatchedText() != "" {
			c.extra = map[string]any{"link": et.GetMatchedText(), "link_title": et.GetTitle()}
		}
	case msg.GetImageMessage() != nil:
		x := msg.GetImageMessage()
		c.typ, c.text, ci = "image", strPtr(x.GetCaption()), x.GetContextInfo()
		c.media = &db.Media{MimeType: x.GetMimetype(), Size: x.GetFileLength()}
	case msg.GetVideoMessage() != nil:
		x := msg.GetVideoMessage()
		c.typ, c.text, ci = "video", strPtr(x.GetCaption()), x.GetContextInfo()
		c.media = &db.Media{MimeType: x.GetMimetype(), Size: x.GetFileLength(), Seconds: x.GetSeconds()}
	case msg.GetAudioMessage() != nil:
		x := msg.GetAudioMessage()
		c.typ, ci = "audio", x.GetContextInfo()
		c.media = &db.Media{MimeType: x.GetMimetype(), Size: x.GetFileLength(), Seconds: x.GetSeconds(), Voice: x.GetPTT()}
	case msg.GetDocumentMessage() != nil:
		x := msg.GetDocumentMessage()
		c.typ, c.text, ci = "document", strPtr(x.GetCaption()), x.GetContextInfo()
		c.media = &db.Media{MimeType: x.GetMimetype(), Size: x.GetFileLength(), FileName: x.GetFileName()}
	case msg.GetStickerMessage() != nil:
		x := msg.GetStickerMessage()
		c.typ, ci = "sticker", x.GetContextInfo()
		c.media = &db.Media{MimeType: x.GetMimetype(), Size: x.GetFileLength()}
	case msg.GetLocationMessage() != nil:
		x := msg.GetLocationMessage()
		c.typ, ci = "location", x.GetContextInfo()
		c.extra = map[string]any{"latitude": x.GetDegreesLatitude(), "longitude": x.GetDegreesLongitude(), "name": x.GetName(), "address": x.GetAddress()}
	case msg.GetLiveLocationMessage() != nil:
		x := msg.GetLiveLocationMessage()
		c.typ, c.text, ci = "location", strPtr(x.GetCaption()), x.GetContextInfo()
		c.extra = map[string]any{"latitude": x.GetDegreesLatitude(), "longitude": x.GetDegreesLongitude(), "live": true}
	case msg.GetContactMessage() != nil:
		x := msg.GetContactMessage()
		c.typ, c.text, ci = "contact", strPtr(x.GetDisplayName()), x.GetContextInfo()
		c.extra = map[string]any{"contacts": []map[string]string{{"name": x.GetDisplayName(), "vcard": x.GetVcard()}}}
	case msg.GetContactsArrayMessage() != nil:
		x := msg.GetContactsArrayMessage()
		list := []map[string]string{}
		for _, ct := range x.GetContacts() {
			list = append(list, map[string]string{"name": ct.GetDisplayName(), "vcard": ct.GetVcard()})
		}
		c.typ, c.text, ci = "contact", strPtr(x.GetDisplayName()), x.GetContextInfo()
		c.extra = map[string]any{"contacts": list}
	case msg.GetPollCreationMessage() != nil || msg.GetPollCreationMessageV3() != nil:
		x := msg.GetPollCreationMessage()
		if x == nil {
			x = msg.GetPollCreationMessageV3()
		}
		opts := []string{}
		for _, o := range x.GetOptions() {
			opts = append(opts, o.GetOptionName())
		}
		c.typ, c.text, ci = "poll", strPtr(x.GetName()), x.GetContextInfo()
		c.extra = map[string]any{"options": opts}
	case msg.GetButtonsResponseMessage() != nil:
		x := msg.GetButtonsResponseMessage()
		c.typ, c.text, ci = "button_reply", strPtr(x.GetSelectedDisplayText()), x.GetContextInfo()
		c.extra = map[string]any{"button_id": x.GetSelectedButtonID()}
	case msg.GetListResponseMessage() != nil:
		x := msg.GetListResponseMessage()
		c.typ, c.text, ci = "list_reply", strPtr(x.GetTitle()), x.GetContextInfo()
		c.extra = map[string]any{"row_id": x.GetSingleSelectReply().GetSelectedRowID()}
	case msg.GetTemplateButtonReplyMessage() != nil:
		x := msg.GetTemplateButtonReplyMessage()
		c.typ, c.text, ci = "button_reply", strPtr(x.GetSelectedDisplayText()), x.GetContextInfo()
		c.extra = map[string]any{"button_id": x.GetSelectedID()}
	default:
		return nil
	}
	if ci != nil && ci.GetStanzaID() != "" {
		c.replyTo = strPtr(ci.GetStanzaID())
	}
	return c
}
