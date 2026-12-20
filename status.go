// Estado de la conexión, código QR, apertura del navegador y salida.
// Sustituyen a lo que antes se veía y se hacía en la consola.
package main

import (
	"net/http"
	"os/exec"
	"sync"

	"rsc.io/qr"
)

// Estados de la conexión que la página sabe mostrar.
const (
	stateConnecting = "connecting" // conectando o reconectando
	stateQR         = "qr"         // esperando a que escanees el código QR
	stateQRExpired  = "qr-expired" // el QR caducó sin escanearse
	stateConnected  = "connected"
	stateSyncing    = "syncing"   // recibiendo lo que llegó mientras wachat estaba cerrado
	stateLoggedOut  = "loggedout" // la sesión se cerró desde el móvil
)

// status guarda el estado actual de la conexión y el último código QR.
type status struct {
	mu      sync.Mutex
	state   string
	code    string // contenido del QR, solo en el estado stateQR
	pending int    // eventos pendientes de recibir, solo en el estado stateSyncing
}

// statusUpdate es el aviso de estado que recibe la página.
type statusUpdate struct {
	State   string `json:"state"`
	Pending int    `json:"pending,omitempty"`
}

// set cambia el estado y avisa a las pestañas abiertas.
func (s *status) set(h *hub, state, code string) {
	s.mu.Lock()
	s.state, s.code, s.pending = state, code, 0
	s.mu.Unlock()
	h.publish("status", statusUpdate{State: state})
}

// setSyncing indica que se están recibiendo los mensajes pendientes.
func (s *status) setSyncing(h *hub, pending int) {
	s.mu.Lock()
	s.state, s.code, s.pending = stateSyncing, "", pending
	s.mu.Unlock()
	h.publish("status", statusUpdate{State: stateSyncing, Pending: pending})
}

// update devuelve el estado actual tal como lo recibe la página.
func (s *status) update() statusUpdate {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == "" {
		return statusUpdate{State: stateConnecting}
	}
	return statusUpdate{State: s.state, Pending: s.pending}
}

// get devuelve el estado actual y el código QR vigente.
func (s *status) get() (state, code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == "" {
		return stateConnecting, ""
	}
	return s.state, s.code
}

// serveStatus devuelve el estado de la conexión.
func (a *app) serveStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, a.status.update())
}

// serveQR devuelve el código QR vigente como imagen PNG.
func (a *app) serveQR(w http.ResponseWriter, r *http.Request) {
	_, code := a.status.get()
	if code == "" {
		http.NotFound(w, r)
		return
	}
	image, err := qr.Encode(code, qr.L)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	image.Scale = 8 // píxeles de imagen por cada punto del QR
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store") // el código cambia cada poco
	w.Write(image.PNG())
}

// serveQuit cierra el programa a petición de la página.
func (a *app) serveQuit(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNoContent)
	a.quitOnce.Do(func() { close(a.quit) })
}

// openBrowser abre la página en el navegador predeterminado de Windows.
func openBrowser() {
	exec.Command("rundll32", "url.dll,FileProtocolHandler", "http://"+listenAddr).Start()
}
