// Envío de archivos: la página sube el archivo y aquí se manda por WhatsApp.
package main

import (
	"context"
	"fmt"
	"image"
	_ "image/jpeg" // para leer el tamaño de los JPG
	_ "image/png"  // para leer el tamaño de los PNG
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

const maxUpload = 100 << 20 // tamaño máximo por archivo: 100 MB

// outFile describe un archivo que la página quiere enviar.
type outFile struct {
	chat    types.JID // chat de destino
	path    string    // dónde quedó guardado en disco
	name    string    // nombre original
	mime    string    // tipo que indica el navegador
	caption string    // pie de foto (puede estar vacío)
	asDoc   bool      // enviar como documento aunque sea una foto o un video
	width   int       // tamaño en píxeles, si es una imagen
	height  int
}

// serveUpload recibe un archivo como cuerpo de la petición y lo envía.
// El chat, el nombre, el pie de foto y el modo ("as=document") llegan como
// parámetros de la URL.
func (a *app) serveUpload(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	chat, ok := a.chatFromRequest(w, query.Get("chat"))
	if !ok {
		return
	}

	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	tmp, err := os.CreateTemp(mediaDir, "tmp-*")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer os.Remove(tmp.Name()) // no hace nada si el envío ya lo renombró

	// Copia el archivo a disco según llega, sin tenerlo entero en RAM.
	_, err = io.Copy(tmp, http.MaxBytesReader(w, r.Body, maxUpload))
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		http.Error(w, "archivo demasiado grande o subida interrumpida", http.StatusBadRequest)
		return
	}

	file := outFile{
		chat:    chat,
		path:    tmp.Name(),
		name:    query.Get("name"),
		mime:    r.Header.Get("Content-Type"),
		caption: strings.TrimSpace(query.Get("caption")),
		asDoc:   query.Get("as") == "document",
	}
	if err := a.sendFile(r.Context(), file); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// sendFile sube el archivo a WhatsApp, envía el mensaje y lo publica en la página.
func (a *app) sendFile(ctx context.Context, f outFile) error {
	kind, mediaType := classify(f.mime, f.asDoc)
	if kind == "image" {
		// El tamaño permite, aquí y en el otro lado, reservar el hueco de la foto.
		f.width, f.height = imageSize(f.path)
	}

	// 1. Subir el archivo cifrado a los servidores de WhatsApp.
	src, err := os.Open(f.path)
	if err != nil {
		return err
	}
	up, err := a.client.UploadReader(ctx, src, nil, mediaType)
	src.Close()
	if err != nil {
		return fmt.Errorf("subir archivo: %w", err)
	}

	// 2. Enviar el mensaje, que solo lleva la referencia y las claves del archivo.
	msg, media := buildMedia(kind, f, up)
	id := a.client.GenerateMessageID()
	resp, err := a.client.SendMessage(ctx, f.chat, msg, whatsmeow.SendRequestExtra{ID: id})
	if err != nil {
		return fmt.Errorf("enviar archivo: %w", err)
	}

	// 3. Conservar nuestra copia con el ID del mensaje para mostrarla en la página.
	// Si el renombrado fallara, la página la descargaría de WhatsApp como cualquier otra.
	_ = os.Rename(f.path, filepath.Join(mediaDir, id))

	a.addMessage(chatMsg{
		Chat:     f.chat.String(),
		ID:       resp.ID,
		TS:       resp.Timestamp.Unix(),
		Text:     f.caption,
		FromMe:   true,
		Kind:     kind,
		FileName: f.name,
		Width:    f.width,
		Height:   f.height,
		mime:     f.mime,
		media:    media,
		sender:   a.ownID().String(),
	})
	return nil
}

// imageSize lee el ancho y el alto de una imagen. Solo mira la cabecera del
// archivo, sin cargar la imagen en memoria. Devuelve ceros si no puede.
func imageSize(path string) (width, height int) {
	file, err := os.Open(path)
	if err != nil {
		return 0, 0
	}
	defer file.Close()
	config, _, err := image.DecodeConfig(file)
	if err != nil {
		return 0, 0
	}
	return config.Width, config.Height
}

// classify decide cómo se envía un archivo según su tipo. Con asDoc se
// envía siempre como documento, sin que WhatsApp lo recomprima.
func classify(mimeType string, asDoc bool) (kind string, mediaType whatsmeow.MediaType) {
	if asDoc {
		return "document", whatsmeow.MediaDocument
	}
	switch mimeType {
	case "image/jpeg", "image/png":
		return "image", whatsmeow.MediaImage
	case "image/webp":
		return "sticker", whatsmeow.MediaImage
	case "video/mp4":
		return "video", whatsmeow.MediaVideo
	case "audio/mpeg", "audio/mp4", "audio/aac", "audio/ogg":
		return "audio", whatsmeow.MediaAudio
	}
	return "document", whatsmeow.MediaDocument
}

// buildMedia crea el mensaje de WhatsApp para un archivo ya subido.
// Devuelve también la parte multimedia, que sirve de referencia de descarga.
func buildMedia(kind string, f outFile, up whatsmeow.UploadResponse) (*waE2E.Message, whatsmeow.DownloadableMessage) {
	size := proto.Uint64(up.FileLength)

	switch kind {
	case "image":
		m := &waE2E.ImageMessage{
			URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath),
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256,
			FileLength: size, Mimetype: proto.String(f.mime), Caption: optional(f.caption),
		}
		if f.width > 0 && f.height > 0 {
			m.Width, m.Height = proto.Uint32(uint32(f.width)), proto.Uint32(uint32(f.height))
		}
		return &waE2E.Message{ImageMessage: m}, m

	case "sticker":
		m := &waE2E.StickerMessage{
			URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath),
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256,
			FileLength: size, Mimetype: proto.String(f.mime),
		}
		return &waE2E.Message{StickerMessage: m}, m

	case "video":
		m := &waE2E.VideoMessage{
			URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath),
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256,
			FileLength: size, Mimetype: proto.String(f.mime), Caption: optional(f.caption),
			StreamingSidecar: up.StreamingSidecar, // permite reproducir mientras descarga
		}
		return &waE2E.Message{VideoMessage: m}, m

	case "audio":
		// Los .ogg se envían como nota de voz; el resto, como archivo de audio.
		voice := f.mime == "audio/ogg"
		mimeType := f.mime
		if voice {
			mimeType = "audio/ogg; codecs=opus"
		}
		m := &waE2E.AudioMessage{
			URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath),
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256,
			FileLength: size, Mimetype: proto.String(mimeType), PTT: proto.Bool(voice),
		}
		return &waE2E.Message{AudioMessage: m}, m
	}

	// Cualquier otro archivo viaja como documento.
	mimeType := f.mime
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	m := &waE2E.DocumentMessage{
		URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath),
		MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256,
		FileLength: size, Mimetype: proto.String(mimeType),
		FileName: proto.String(f.name), Title: proto.String(f.name), Caption: optional(f.caption),
	}
	return &waE2E.Message{DocumentMessage: m}, m
}

// optional devuelve nil para un texto vacío, para no enviar campos en blanco.
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}