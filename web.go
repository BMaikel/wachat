// Servidor web local: sirve la página, empuja mensajes en vivo y atiende sus peticiones.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"go.mau.fi/whatsmeow/types"
)

const (
	listenAddr  = "127.0.0.1:8765" // solo accesible desde este PC
	pageHistory = 200              // mensajes que se cargan al abrir un chat
	maxHistory  = 5000             // tope al pedir mensajes anteriores
	mediaDir    = "media"          // carpeta donde se guarda la multimedia descargada
)

//go:embed index.html
var indexHTML []byte

// Fuente de emojis: Noto Color Emoji de Google (licencia SIL OFL 1.1), para
// que se vean modernos también en Windows 10. Va dentro del .exe.
//
//go:embed emoji.woff2
var emojiFont []byte

// liveEvent es un aviso en vivo para la página.
type liveEvent struct {
	name string // "message", "reaction", "read", "status", "history" o "synced" (puesta al día terminada)
	data any    // contenido, se envía como JSON
}

// reactionUpdate avisa de las reacciones actuales de un mensaje.
type reactionUpdate struct {
	Chat      string   `json:"chat"`
	ID        string   `json:"id"`
	Reactions []string `json:"reactions"`
}

// readUpdate avisa de que un chat ya no tiene mensajes sin leer.
type readUpdate struct {
	Chat string `json:"chat"`
}

// hub reparte los avisos en vivo a las pestañas abiertas.
// No guarda nada: el historial vive en disco.
type hub struct {
	mu   sync.Mutex
	subs map[chan liveEvent]struct{}
}

func newHub() *hub {
	return &hub{subs: make(map[chan liveEvent]struct{})}
}

// publish envía un aviso a todas las pestañas conectadas.
func (h *hub) publish(name string, data any) {
	h.mu.Lock()
	defer h.mu.Unlock()

	for ch := range h.subs {
		select {
		case ch <- liveEvent{name, data}:
		default: // pestaña atascada: se salta para no bloquear a las demás
		}
	}
}

// subscribe devuelve un canal por el que llegan los avisos.
func (h *hub) subscribe() chan liveEvent {
	h.mu.Lock()
	defer h.mu.Unlock()

	ch := make(chan liveEvent, 32)
	h.subs[ch] = struct{}{}
	return ch
}

func (h *hub) unsubscribe(ch chan liveEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.subs, ch)
}

// serveWeb atiende la página en el puerto ya reservado.
// Bloquea mientras el servidor funciona.
func (a *app) serveWeb(listener net.Listener) error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", serveIndex)
	mux.HandleFunc("GET /events", a.serveEvents)             // avisos en vivo
	mux.HandleFunc("GET /chats", a.serveChats)               // lista de chats agregados
	mux.HandleFunc("POST /chats", a.serveAddChat)            // agregar un chat
	mux.HandleFunc("DELETE /chats", a.serveDelChat)          // quitar un chat
	mux.HandleFunc("GET /messages", a.serveMessages)         // historial de un chat
	mux.HandleFunc("GET /search", a.serveSearch)             // buscar contactos y grupos
	mux.HandleFunc("POST /send", a.serveSend)                // enviar texto
	mux.HandleFunc("POST /react", a.serveReact)              // reaccionar a un mensaje
	mux.HandleFunc("POST /read", a.serveRead)                // marcar un chat como leído
	mux.HandleFunc("POST /history", a.serveHistory)          // pedir mensajes antiguos al móvil
	mux.HandleFunc("POST /upload", a.serveUpload)            // enviar un archivo
	mux.HandleFunc("GET /media/{id}", a.serveMedia)          // multimedia de un mensaje
	mux.HandleFunc("GET /avatar", a.serveAvatar)             // foto de perfil de un chat
	mux.HandleFunc("GET /status", a.serveStatus)             // estado de la conexión
	mux.HandleFunc("GET /qr.png", a.serveQR)                 // código QR para vincular
	mux.HandleFunc("POST /quit", a.serveQuit)                // cerrar el programa
	mux.HandleFunc("POST /gap", a.serveGapDismiss)           // ignorar el aviso de historial incompleto
	mux.HandleFunc("GET /settings", a.serveSettings)         // preferencias de apariencia
	mux.HandleFunc("POST /settings", a.serveSaveSettings)    // guardar preferencias
	mux.HandleFunc("GET /background", a.serveBackground)     // imagen de fondo del chat
	mux.HandleFunc("POST /background", a.serveSetBackground) // cambiar la imagen de fondo
	mux.HandleFunc("DELETE /background", a.serveDelBackground)
	mux.HandleFunc("GET /emoji.woff2", serveEmojiFont) // fuente de emojis
	return http.Serve(listener, localOnly(mux))
}

// localOnly rechaza peticiones que no vengan de nuestra propia página,
// para que otras webs abiertas en el navegador no puedan usar este servidor.
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if r.Host != listenAddr || (origin != "" && origin != "http://"+listenAddr) {
			http.Error(w, "acceso no permitido", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// writeJSON responde con un valor en formato JSON.
func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(value)
}

// readJSON lee el cuerpo JSON de una petición. Si es inválido, responde con
// un error y devuelve false.
func readJSON(w http.ResponseWriter, r *http.Request, value any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10) // límite de 64 KB
	if err := json.NewDecoder(r.Body).Decode(value); err != nil {
		http.Error(w, "petición inválida", http.StatusBadRequest)
		return false
	}
	return true
}

// chatFromRequest valida el chat que indica la página. Si no es un chat
// agregado, responde con un error y devuelve false.
func (a *app) chatFromRequest(w http.ResponseWriter, value string) (types.JID, bool) {
	chat, ok := a.parseTracked(value)
	if !ok {
		http.Error(w, "chat desconocido", http.StatusNotFound)
	}
	return chat, ok
}

func serveIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(indexHTML)
}

// serveEmojiFont entrega la fuente de emojis. El navegador solo la pide
// cuando aparece algún emoji en pantalla, y la guarda un día en caché.
func serveEmojiFont(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "font/woff2")
	w.Header().Set("Cache-Control", "max-age=86400")
	w.Write(emojiFont)
}

// serveEvents mantiene abierta la conexión y empuja cada aviso en vivo (SSE).
func (a *app) serveEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming no soportado", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")

	ch := a.hub.subscribe()
	defer a.hub.unsubscribe(ch)

	fmt.Fprint(w, ": conectado\n\n") // comentario SSE: confirma la conexión
	flusher.Flush()

	for {
		select {
		case ev := <-ch:
			data, _ := json.Marshal(ev.data)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.name, data)
			flusher.Flush()
		case <-r.Context().Done():
			return // la pestaña se cerró
		}
	}
}

// serveChats devuelve los chats agregados con su último mensaje.
func (a *app) serveChats(w http.ResponseWriter, r *http.Request) {
	chats, err := a.history.chats()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, chats)
}

// serveAddChat agrega un chat a partir de un resultado del buscador.
func (a *app) serveAddChat(w http.ResponseWriter, r *http.Request) {
	var body struct {
		JID  string `json:"jid"`
		Name string `json:"name"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	jid, err := types.ParseJID(body.JID)
	isChat := jid.Server == types.DefaultUserServer || jid.Server == types.HiddenUserServer ||
		jid.Server == types.GroupServer
	if err != nil || jid.User == "" || !isChat {
		http.Error(w, "identificador de chat inválido", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = jid.User
	}
	if err := a.addChat(jid, name); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// serveDelChat quita un chat de la lista.
func (a *app) serveDelChat(w http.ResponseWriter, r *http.Request) {
	chat, ok := a.chatFromRequest(w, r.URL.Query().Get("chat"))
	if !ok {
		return
	}
	if err := a.removeChat(chat); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// serveMessages devuelve los últimos mensajes guardados de un chat.
// La página puede pedir más con el parámetro "limit".
func (a *app) serveMessages(w http.ResponseWriter, r *http.Request) {
	chat, ok := a.chatFromRequest(w, r.URL.Query().Get("chat"))
	if !ok {
		return
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 {
		limit = pageHistory
	}
	limit = min(limit, maxHistory)

	msgs, err := a.history.recent(chat.String(), limit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, msgs)
}

// serveSearch busca contactos y grupos por nombre.
func (a *app) serveSearch(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, a.search(r.Context(), r.URL.Query().Get("q")))
}

// serveSend recibe {"chat", "text", "replyTo"} y lo envía por WhatsApp.
// "replyTo" es opcional: el ID del mensaje al que se responde.
func (a *app) serveSend(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Chat    string `json:"chat"`
		Text    string `json:"text"`
		ReplyTo string `json:"replyTo"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	chat, ok := a.chatFromRequest(w, body.Chat)
	if !ok {
		return
	}
	text := strings.TrimSpace(body.Text)
	if text == "" {
		http.Error(w, "mensaje vacío", http.StatusBadRequest)
		return
	}
	if err := a.sendText(r.Context(), chat, text, body.ReplyTo); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// serveReact recibe {"chat", "id", "emoji"} y reacciona a ese mensaje.
// Un emoji vacío quita tu reacción.
func (a *app) serveReact(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Chat  string `json:"chat"`
		ID    string `json:"id"`
		Emoji string `json:"emoji"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	chat, ok := a.chatFromRequest(w, body.Chat)
	if !ok {
		return
	}
	if err := a.sendReaction(r.Context(), chat, body.ID, body.Emoji); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// serveRead recibe {"chat"} y marca como leídos los mensajes de ese chat.
// La página lo llama cuando tienes el chat abierto y a la vista.
func (a *app) serveRead(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Chat string `json:"chat"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	chat, ok := a.chatFromRequest(w, body.Chat)
	if !ok {
		return
	}
	if err := a.markChatRead(r.Context(), chat); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// serveHistory recibe {"chat", "gap"} y pide al móvil mensajes anteriores de
// ese chat. Con "gap" a true, rellena el hueco que dejó quitar el chat.
// Los mensajes llegan después, con un aviso "history" a la página.
func (a *app) serveHistory(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Chat string `json:"chat"`
		Gap  bool   `json:"gap"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	chat, ok := a.chatFromRequest(w, body.Chat)
	if !ok {
		return
	}
	if err := a.requestHistory(r.Context(), chat, body.Gap); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// serveGapDismiss recibe {"chat"} y deja de avisar del historial incompleto.
func (a *app) serveGapDismiss(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Chat string `json:"chat"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	chat, ok := a.chatFromRequest(w, body.Chat)
	if !ok {
		return
	}
	if err := a.history.clearGap(chat.String()); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// serveMedia entrega la multimedia de un mensaje, descargándola si hace falta.
// Con "size=preview", las fotos se entregan reducidas al tamaño del chat.
func (a *app) serveMedia(w http.ResponseWriter, r *http.Request) {
	msg, ok := a.history.find(r.URL.Query().Get("chat"), r.PathValue("id"))
	if !ok || (msg.media == nil && msg.link == nil) || !safeName(msg.ID) {
		http.NotFound(w, r)
		return
	}

	path := filepath.Join(mediaDir, msg.ID)
	if err := a.ensureDownloaded(msg, path); err != nil {
		http.Error(w, "no se pudo descargar: "+err.Error(), http.StatusBadGateway)
		return
	}

	if (msg.Kind == "image" || msg.Kind == "link") && r.URL.Query().Get("size") == "preview" {
		if preview := a.previewPath(path); preview != "" {
			path = preview
		}
	}

	if msg.Kind == "link" {
		w.Header().Set("Content-Type", "image/jpeg")
	} else {
		w.Header().Set("Content-Type", safeMime(msg))
	}
	w.Header().Set("X-Content-Type-Options", "nosniff") // que el navegador no adivine el tipo
	// El archivo de un mensaje no cambia nunca: el navegador puede guardarlo
	// y volver a mostrarlo sin pedirlo otra vez.
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	if msg.Kind == "document" {
		// Los documentos se descargan siempre; nunca se abren dentro de la página.
		w.Header().Set("Content-Disposition",
			mime.FormatMediaType("attachment", map[string]string{"filename": msg.FileName}))
	}
	http.ServeFile(w, r, path) // permite saltar dentro de videos y audios
}

// ensureDownloaded descarga el archivo a disco si aún no está.
func (a *app) ensureDownloaded(msg chatMsg, path string) error {
	a.downloads.Lock()
	defer a.downloads.Unlock()

	if _, err := os.Stat(path); err == nil {
		return nil // ya descargado
	}
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		return err
	}

	// Se descarga a un archivo temporal y se renombra al terminar,
	// para no dejar archivos a medias si algo falla.
	tmp, err := os.CreateTemp(mediaDir, "tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no hace nada si ya se renombró

	// Sin el contexto de la petición: el navegador cancela y repite peticiones
	// de video, y no queremos abortar la descarga por eso.
	if msg.link != nil {
		// Imagen de un enlace: es pequeña y la librería la entrega en memoria.
		var data []byte
		if data, err = a.client.DownloadThumbnail(context.Background(), msg.link); err == nil {
			_, err = tmp.Write(data)
		}
	} else {
		err = a.client.DownloadToFile(context.Background(), msg.media, tmp)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// safeMime devuelve el tipo declarado solo si corresponde a la clase de mensaje.
func safeMime(m chatMsg) string {
	prefixes := map[string]string{
		"image": "image/", "sticker": "image/",
		"video": "video/", "gif": "video/",
		"audio": "audio/",
	}
	prefix := prefixes[m.Kind]
	if prefix != "" && strings.HasPrefix(m.mime, prefix) && !strings.Contains(m.mime, "svg") {
		return m.mime
	}
	return "application/octet-stream"
}

// safeName comprueba que un ID solo tenga letras, dígitos, '-' o '_',
// porque se usa como nombre de archivo.
func safeName(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		isLetter := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		isDigit := r >= '0' && r <= '9'
		if !isLetter && !isDigit && r != '-' && r != '_' {
			return false
		}
	}
	return true
}
