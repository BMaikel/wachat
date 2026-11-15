// Fotos de perfil de los chats agregados, guardadas en disco como miniaturas.
package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

const (
	avatarDir = "avatars"          // carpeta donde se guardan las miniaturas
	avatarTTL = 7 * 24 * time.Hour // cada cuánto se vuelve a pedir una foto
	maxAvatar = 1 << 20            // tamaño máximo aceptado: 1 MB
)

// serveAvatar entrega la foto de perfil de un chat agregado.
// Responde 404 si no tiene foto; la página muestra entonces la inicial.
func (a *app) serveAvatar(w http.ResponseWriter, r *http.Request) {
	chat, ok := a.chatFromRequest(w, r.URL.Query().Get("chat"))
	if !ok {
		return
	}
	if !safeName(chat.User) { // forma parte del nombre de archivo
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(avatarDir, chat.User+"_"+chat.Server+".jpg")
	a.refreshAvatar(r.Context(), chat, path)

	// Un archivo vacío significa "sin foto".
	info, err := os.Stat(path)
	if err != nil || info.Size() == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "max-age=3600") // el navegador la reutiliza una hora
	http.ServeFile(w, r, path)
}

// refreshAvatar descarga la miniatura si no está guardada o está caducada.
func (a *app) refreshAvatar(ctx context.Context, chat types.JID, path string) {
	a.avatars.Lock()
	defer a.avatars.Unlock()

	if info, err := os.Stat(path); err == nil && time.Since(info.ModTime()) < avatarTTL {
		return // la guardada sigue vigente
	}
	if !a.client.IsConnected() {
		return // sin conexión: se usa la guardada, si la hay
	}

	var data []byte
	picture, err := a.client.GetProfilePictureInfo(ctx, chat, &whatsmeow.GetProfilePictureParams{Preview: true})
	switch {
	case errors.Is(err, whatsmeow.ErrProfilePictureNotSet),
		errors.Is(err, whatsmeow.ErrProfilePictureUnauthorized):
		// Sin foto, o su privacidad la oculta: se guarda vacío.
	case err != nil:
		return // fallo pasajero: se reintentará la próxima vez
	case picture != nil && picture.URL != "":
		if data, err = download(ctx, picture.URL); err != nil {
			return
		}
	}

	if err := os.MkdirAll(avatarDir, 0o755); err == nil {
		os.WriteFile(path, data, 0o644)
	}
}

// download descarga una imagen pequeña por HTTP.
func download(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("descarga rechazada: " + resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxAvatar))
}
