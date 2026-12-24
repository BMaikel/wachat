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
	Kind     string `json:"kind,omitempty"`     // image, video, gif, audio, sticker, document, link
	FileName string `json:"fileName,omitempty"` // solo documentos
	Thumb    string `json:"thumb,omitempty"`    // miniatura JPEG en base64 (fotos y videos)
	Width    int    `json:"w,omitempty"`        // ancho en píxeles (fotos y videos)
	Height   int    `json:"h,omitempty"`        // alto en píxeles (fotos y videos)

	LinkURL   string `json:"linkUrl,omitempty"`   // tarjeta de enlace: a dónde lleva
	LinkTitle string `json:"linkTitle,omitempty"` // tarjeta de enlace: título de la web
	LinkDesc  string `json:"linkDesc,omitempty"`  // tarjeta de enlace: descripción

	QuoteAuthor string   `json:"quoteAuthor,omitempty"` // autor del mensaje citado
	QuoteText   string   `json:"quoteText,omitempty"`   // resumen del mensaje citado
	Reactions   []string `json:"reactions,omitempty"`   // emojis con los que reaccionaron

	mime      string                        // tipo declarado por quien envía
	media     whatsmeow.DownloadableMessage // referencia para descargar bajo demanda
	link      *waE2E.ExtendedTextMessage    // referencia de la imagen de un enlace
	quoteFrom string                        // identificador de quien escribió el mensaje citado
	sender    string                        // identificador de quien escribió este mensaje
	unread    bool                          // recibido y aún no marcado como leído
}

// Nombres de cada tipo de mensaje, para resumir un mensaje citado sin texto.
var kindNames = map[string]string{
	"image": "Foto", "video": "Video", "gif": "GIF",
	"audio": "Audio", "sticker": "Sticker", "document": "Documento",
}

// newChatMsg convierte un mensaje recibido en el chat indicado. Devuelve false
// si no hay nada que mostrar (avisos internos del protocolo, etc.).
func newChatMsg(e *events.Message, chat string) (chatMsg, bool) {
	out := chatMsg{
		Chat:   chat,
		ID:     e.Info.ID,
		TS:     e.Info.Timestamp.Unix(),
		FromMe: e.Info.IsFromMe,
		sender: e.Info.Sender.ToNonAD().String(),
		unread: !e.Info.IsFromMe,
	}
	if e.Info.IsGroup && !e.Info.IsFromMe {
		out.Author = e.Info.PushName
	}
	if !out.setContent(e.Message, e.IsLottieSticker) {
		return chatMsg{}, false
	}
	out.setQuote(e.Message)
	return out, true
}

// setContent rellena el texto y la multimedia a partir del mensaje de WhatsApp.
// Devuelve false si el mensaje no tiene contenido que mostrar.
func (c *chatMsg) setContent(m *waE2E.Message, lottie bool) bool {
	switch {
	case m.GetConversation() != "":
		c.Text = m.GetConversation()

	case m.GetExtendedTextMessage() != nil: // texto con formato, links o citas
		c.Text = m.GetExtendedTextMessage().GetText()
		c.setLink(m.GetExtendedTextMessage())

	case m.GetImageMessage() != nil:
		img := m.GetImageMessage()
		c.Kind, c.Text = "image", img.GetCaption()
		c.mime, c.media = img.GetMimetype(), img
		// Tamaño y miniatura: la página reserva el hueco exacto antes de descargar.
		c.Width, c.Height = int(img.GetWidth()), int(img.GetHeight())
		c.Thumb = base64.StdEncoding.EncodeToString(img.GetJPEGThumbnail())

	case m.GetVideoMessage() != nil:
		c.setVideo(m.GetVideoMessage())

	case m.GetPtvMessage() != nil: // videomensaje circular
		c.setVideo(m.GetPtvMessage())

	case m.GetAudioMessage() != nil: // audios y notas de voz
		audio := m.GetAudioMessage()
		c.Kind = "audio"
		c.mime, c.media = audio.GetMimetype(), audio

	case m.GetStickerMessage() != nil:
		sticker := m.GetStickerMessage()
		if lottie || sticker.GetIsLottie() {
			// Formato de animación propio de Meta que el navegador no entiende.
			c.Text = "[sticker animado no compatible]"
			break
		}
		c.Kind = "sticker"
		c.mime, c.media = sticker.GetMimetype(), sticker

	case m.GetDocumentMessage() != nil:
		doc := m.GetDocumentMessage()
		c.Kind, c.Text = "document", doc.GetCaption()
		c.FileName = doc.GetFileName()
		c.mime, c.media = doc.GetMimetype(), doc

	case m.GetLocationMessage() != nil, m.GetContactMessage() != nil:
		c.Text = "[tipo de mensaje aún no compatible]"

	default:
		return false
	}
	return true
}

// setQuote rellena el resumen del mensaje citado, si este mensaje responde a otro.
func (c *chatMsg) setQuote(m *waE2E.Message) {
	ctx := contextOf(m)
	quoted := ctx.GetQuotedMessage()
	if quoted == nil {
		return
	}
	// Se reutiliza setContent para saber qué texto o tipo tenía el citado.
	var q chatMsg
	q.setContent(quoted, false)
	c.QuoteText = q.summary()
	c.quoteFrom = ctx.GetParticipant()
}

// summary resume un mensaje en una línea: su texto o, si no tiene, su tipo.
func (c *chatMsg) summary() string {
	if c.Text != "" {
		return c.Text
	}
	if name := kindNames[c.Kind]; name != "" {
		return name
	}
	return "Mensaje"
}

// contextOf devuelve los datos de contexto (cita) de un mensaje, que WhatsApp
// guarda dentro de la parte concreta según el tipo de mensaje.
func contextOf(m *waE2E.Message) *waE2E.ContextInfo {
	switch {
	case m.GetExtendedTextMessage() != nil:
		return m.GetExtendedTextMessage().GetContextInfo()
	case m.GetImageMessage() != nil:
		return m.GetImageMessage().GetContextInfo()
	case m.GetVideoMessage() != nil:
		return m.GetVideoMessage().GetContextInfo()
	case m.GetPtvMessage() != nil:
		return m.GetPtvMessage().GetContextInfo()
	case m.GetAudioMessage() != nil:
		return m.GetAudioMessage().GetContextInfo()
	case m.GetStickerMessage() != nil:
		return m.GetStickerMessage().GetContextInfo()
	case m.GetDocumentMessage() != nil:
		return m.GetDocumentMessage().GetContextInfo()
	}
	return nil
}

// setVideo rellena los datos de un video. Los GIF llegan como video marcado.
func (c *chatMsg) setVideo(v *waE2E.VideoMessage) {
	c.Kind = "video"
	if v.GetGifPlayback() {
		c.Kind = "gif"
	}
	c.Text = v.GetCaption()
	c.Thumb = base64.StdEncoding.EncodeToString(v.GetJPEGThumbnail())
	c.Width, c.Height = int(v.GetWidth()), int(v.GetHeight())
	c.mime, c.media = v.GetMimetype(), v
}
