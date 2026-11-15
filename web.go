// Servidor web local: sirve la página, empuja mensajes en vivo y recibe envíos.
package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"context"
	"mime"
	"os"
	"path/filepath"
)

const (
	listenAddr = "127.0.0.1:8765" // solo accesible desde este PC
	maxHistory = 200              // mensajes que se conservan en RAM
	mediaDir   = "media"          // carpeta donde se guarda la multimedia descargada
)

//go:embed index.html
var indexHTML []byte

// hub guarda los mensajes recientes y los reparte a las pestañas abiertas.
type hub struct {
	mu      sync.Mutex
	history []chatMsg
	subs    map[chan chatMsg]struct{}
}

func newHub() *hub {
	return &hub{subs: make(map[chan chatMsg]struct{})}
}

// find busca un mensaje reciente por su ID.
func (h *hub) find(id string) (chatMsg, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	for _, m := range h.history {
		if m.ID == id {
			return m, true
		}
	}
	return chatMsg{}, false
}

// publish guarda un mensaje y lo envía a todas las pestañas conectadas.
func (h *hub) publish(m chatMsg) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.history = append(h.history, m)
	if len(h.history) > maxHistory {
		h.history = h.history[len(h.history)-maxHistory:]
	}
	for ch := range h.subs {
		select {
		case ch <- m:
		default: // pestaña atascada: se salta para no bloquear a las demás
		}
	}
}

// subscribe devuelve los mensajes ya recibidos y un canal con los nuevos.
func (h *hub) subscribe() ([]chatMsg, chan chatMsg) {
	h.mu.Lock()
	defer h.mu.Unlock()

	ch := make(chan chatMsg, 32)
	h.subs[ch] = struct{}{}
	return append([]chatMsg(nil), h.history...), ch
}

func (h *hub) unsubscribe(ch chan chatMsg) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.subs, ch)
}

// serveWeb arranca el servidor local. Bloquea mientras el servidor funciona.
func (a *app) serveWeb() error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", serveIndex)
	mux.HandleFunc("GET /events", a.serveEvents)
	mux.HandleFunc("POST /send", a.serveSend)
	mux.HandleFunc("GET /media/{id}", a.serveMedia)
	mux.HandleFunc("POST /upload", a.serveUpload)
	return http.ListenAndServe(listenAddr, localOnly(mux))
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

func serveIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(indexHTML)
}

// serveEvents mantiene abierta la conexión y empuja cada mensaje (SSE).
func (a *app) serveEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming no soportado", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")

	backlog, ch := a.hub.subscribe()
	defer a.hub.unsubscribe(ch)

	write := func(m chatMsg) {
		data, _ := json.Marshal(m)
		fmt.Fprintf(w, "data: %s\n\n", data)
	}

	// Primero lo ya recibido en esta sesión; después, lo nuevo según llega.
	for _, m := range backlog {
		write(m)
	}
	flusher.Flush()

	for {
		select {
		case m := <-ch:
			write(m)
			flusher.Flush()
		case <-r.Context().Done():
			return // la pestaña se cerró
		}
	}
}

// serveSend recibe {"text": "..."} de la página y lo envía por WhatsApp.
func (a *app) serveSend(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text string `json:"text"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10) // límite de 64 KB
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "petición inválida", http.StatusBadRequest)
		return
	}
	text := strings.TrimSpace(body.Text)
	if text == "" {
		http.Error(w, "mensaje vacío", http.StatusBadRequest)
		return
	}
	if err := a.sendText(r.Context(), text); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// serveMedia entrega la multimedia de un mensaje, descargándola si hace falta.
func (a *app) serveMedia(w http.ResponseWriter, r *http.Request) {
	msg, ok := a.hub.find(r.PathValue("id"))
	if !ok || msg.media == nil || !safeName(msg.ID) {
		http.NotFound(w, r)
		return
	}

	path := filepath.Join(mediaDir, msg.ID)
	if err := a.ensureDownloaded(msg, path); err != nil {
		http.Error(w, "no se pudo descargar: "+err.Error(), http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", safeMime(msg))
	w.Header().Set("X-Content-Type-Options", "nosniff") // que el navegador no adivine el tipo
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
	err = a.client.DownloadToFile(context.Background(), msg.media, tmp)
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