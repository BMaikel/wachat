// Traduce los mensajes de WhatsApp al formato que usa la página.
package main

import (
	"encoding/base64"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types/events"
)

// chatMsg es un mensaje tal como lo recibe la página.
// Los campos en minúscula son internos y no se envían al navegador.
type chatMsg struct {
	Chat     string `json:"chat"`             // identificador del chat
	ID       string `json:"id"`               // ID del mensaje en WhatsApp
	TS       int64  `json:"ts"`               // fecha en segundos Unix
	Author   string `json:"author,omitempty"` // solo se rellena en grupos
	Text     string `json:"text"`             // texto o pie de foto
	FromMe   bool   `json:"fromMe"`
	Kind     string `json:"kind,omitempty"`     // image, video, gif, audio, sticker, document
	FileName string `json:"fileName,omitempty"` // solo documentos
	Thumb    string `json:"thumb,omitempty"`    // miniatura JPEG en base64 (videos)

	mime  string                        // tipo declarado por quien envía
	media whatsmeow.DownloadableMessage // referencia para descargar bajo demanda
}

// newChatMsg convierte un mensaje recibido en el chat indicado. Devuelve false
// si no hay nada que mostrar (reacciones, avisos internos del protocolo, etc.).
func newChatMsg(e *events.Message, chat string) (chatMsg, bool) {
	m := e.Message
	out := chatMsg{
		Chat:   chat,
		ID:     e.Info.ID,
		TS:     e.Info.Timestamp.Unix(),
		FromMe: e.Info.IsFromMe,
	}
	if e.Info.IsGroup && !e.Info.IsFromMe {
		out.Author = e.Info.PushName
	}

	switch {
	case m.GetConversation() != "":
		out.Text = m.GetConversation()

	case m.GetExtendedTextMessage() != nil: // texto con formato, links o citas
		out.Text = m.GetExtendedTextMessage().GetText()

	case m.GetImageMessage() != nil:
		img := m.GetImageMessage()
		out.Kind, out.Text = "image", img.GetCaption()
		out.mime, out.media = img.GetMimetype(), img

	case m.GetVideoMessage() != nil:
		out.setVideo(m.GetVideoMessage())

	case m.GetPtvMessage() != nil: // videomensaje circular
		out.setVideo(m.GetPtvMessage())

	case m.GetAudioMessage() != nil: // audios y notas de voz
		audio := m.GetAudioMessage()
		out.Kind = "audio"
		out.mime, out.media = audio.GetMimetype(), audio

	case m.GetStickerMessage() != nil:
		sticker := m.GetStickerMessage()
		if e.IsLottieSticker || sticker.GetIsLottie() {
			// Formato de animación propio de Meta que el navegador no entiende.
			out.Text = "[sticker animado no compatible]"
			break
		}
		out.Kind = "sticker"
		out.mime, out.media = sticker.GetMimetype(), sticker

	case m.GetDocumentMessage() != nil:
		doc := m.GetDocumentMessage()
		out.Kind, out.Text = "document", doc.GetCaption()
		out.FileName = doc.GetFileName()
		out.mime, out.media = doc.GetMimetype(), doc

	case m.GetLocationMessage() != nil, m.GetContactMessage() != nil:
		out.Text = "[tipo de mensaje aún no compatible]"

	default:
		return chatMsg{}, false
	}
	return out, true
}

// setVideo rellena los datos de un video. Los GIF llegan como video marcado.
func (c *chatMsg) setVideo(v *waE2E.VideoMessage) {
	c.Kind = "video"
	if v.GetGifPlayback() {
		c.Kind = "gif"
	}
	c.Text = v.GetCaption()
	c.Thumb = base64.StdEncoding.EncodeToString(v.GetJPEGThumbnail())
	c.mime, c.media = v.GetMimetype(), v
}