// Preferencias de apariencia: el fondo del chat. Se guardan junto al .exe,
// en settings.json y background.jpg, así valen para cualquier navegador.
package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"regexp"
)

const (
	settingsFile   = "settings.json"
	backgroundFile = "background.jpg"
	maxBackground  = 8 << 20 // tamaño máximo de la imagen de fondo: 8 MB
)

// settings son las preferencias que guarda el usuario.
type settings struct {
	BgColor string `json:"bgColor"` // color de fondo, como #14171c
	BgFit   string `json:"bgFit"`   // cómo encaja la imagen: cover, contain o tile
	BgPos   string `json:"bgPos"`   // qué parte se ve: center, top o bottom
	BgDim   int    `json:"bgDim"`   // cuánto se oscurece la imagen, de 0 a 90 (%)

	// Datos que calcula el programa; no se guardan en settings.json.
	HasBg     bool  `json:"hasBg"`     // hay una imagen de fondo guardada
	BgVersion int64 `json:"bgVersion"` // cambia con cada imagen, para que el navegador la recargue
}

var colorPattern = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// defaultSettings son las preferencias antes de que el usuario cambie nada.
func defaultSettings() settings {
	return settings{BgColor: "#14171c", BgFit: "cover", BgPos: "center", BgDim: 40}
}

// normalize sustituye por los valores de fábrica lo que no sea válido.
func (s *settings) normalize() {
	def := defaultSettings()
	if !colorPattern.MatchString(s.BgColor) {
		s.BgColor = def.BgColor
	}
	if s.BgFit != "cover" && s.BgFit != "contain" && s.BgFit != "tile" {
		s.BgFit = def.BgFit
	}
	if s.BgPos != "center" && s.BgPos != "top" && s.BgPos != "bottom" {
		s.BgPos = def.BgPos
	}
	s.BgDim = min(max(s.BgDim, 0), 90)
}

// loadSettings lee las preferencias del disco y comprueba si hay imagen de fondo.
func (a *app) loadSettings() settings {
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()

	s := defaultSettings()
	if data, err := os.ReadFile(settingsFile); err == nil {
		json.Unmarshal(data, &s)
	}
	s.normalize()

	s.HasBg, s.BgVersion = false, 0
	if info, err := os.Stat(backgroundFile); err == nil && info.Size() > 0 {
		s.HasBg, s.BgVersion = true, info.ModTime().Unix()
	}
	return s
}

// serveSettings devuelve las preferencias actuales.
func (a *app) serveSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, a.loadSettings())
}

// serveSaveSettings guarda las preferencias que envía la página.
func (a *app) serveSaveSettings(w http.ResponseWriter, r *http.Request) {
	s := defaultSettings()
	if !readJSON(w, r, &s) {
		return
	}
	s.normalize()
	s.HasBg, s.BgVersion = false, 0 // no se guardan: se calculan al leer

	data, _ := json.MarshalIndent(s, "", "  ")
	a.settingsMu.Lock()
	err := os.WriteFile(settingsFile, data, 0o644)
	a.settingsMu.Unlock()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, a.loadSettings())
}

// serveBackground entrega la imagen de fondo.
func (a *app) serveBackground(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// La dirección lleva la versión (?v=...), así que se puede guardar en caché.
	w.Header().Set("Cache-Control", "max-age=31536000, immutable")
	http.ServeFile(w, r, backgroundFile)
}

// serveSetBackground guarda la imagen de fondo. La página la envía ya
// reducida al tamaño de la pantalla y convertida a JPEG.
func (a *app) serveSetBackground(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBackground))
	if err != nil {
		http.Error(w, "imagen demasiado grande", http.StatusBadRequest)
		return
	}
	// Solo se aceptan JPEG: todos empiezan por estos tres bytes.
	if !bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF}) {
		http.Error(w, "la imagen debe ser JPEG", http.StatusBadRequest)
		return
	}
	a.settingsMu.Lock()
	err = os.WriteFile(backgroundFile, data, 0o644)
	a.settingsMu.Unlock()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, a.loadSettings())
}

// serveDelBackground quita la imagen de fondo.
func (a *app) serveDelBackground(w http.ResponseWriter, r *http.Request) {
	a.settingsMu.Lock()
	err := os.Remove(backgroundFile)
	a.settingsMu.Unlock()
	if err != nil && !os.IsNotExist(err) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, a.loadSettings())
}
