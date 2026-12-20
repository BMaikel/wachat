// Vistas previas de fotos: una copia reducida al tamaño con que se ven en el
// chat. Así el navegador no decodifica la foto entera (una de 12 megapíxeles
// ocupa unos 48 MB en memoria) solo para mostrarla en un marco pequeño.
package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/jpeg"
	"os"

	"golang.org/x/image/draw"
)

const (
	// El doble del marco del chat (330×360), para que se vea nítida en
	// pantallas de alta densidad.
	previewMaxW    = 660
	previewMaxH    = 720
	previewQuality = 80
)

// previewPath devuelve la vista previa de una foto ya descargada y la crea
// si aún no existe. Devuelve "" si no se pudo crear (se usará el original).
func (a *app) previewPath(original string) string {
	path := original + ".preview"
	if _, err := os.Stat(path); err == nil {
		return path
	}

	// De una en una: decodificar una foto grande ocupa memoria un momento.
	a.previews.Lock()
	defer a.previews.Unlock()
	if _, err := os.Stat(path); err == nil {
		return path // la creó otra petición mientras esta esperaba
	}
	if err := makePreview(original, path); err != nil {
		return ""
	}
	return path
}

// makePreview escribe en dst la vista previa de la foto src. Si no hace falta
// o no conviene reducirla, la vista previa es una copia exacta del original.
func makePreview(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	small, ok := shrinkJPEG(data)
	if ok {
		data = small
	}
	// Se escribe en un temporal y se renombra, para no dejar archivos a medias.
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// shrinkJPEG reduce un JPEG para que quepa en el tamaño de vista previa.
// Devuelve false si no hace falta o no conviene: la foto ya es pequeña, no
// es JPEG (un PNG perdería su transparencia), lleva una orientación EXIF que
// habría que aplicar a mano, o no se puede leer.
func shrinkJPEG(data []byte) ([]byte, bool) {
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || format != "jpeg" {
		return nil, false
	}
	if config.Width <= previewMaxW && config.Height <= previewMaxH {
		return nil, false
	}
	if exifOrientation(data) > 1 {
		return nil, false // el navegador sí la gira bien a partir del original
	}

	photo, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, false
	}
	scale := min(float64(previewMaxW)/float64(config.Width), float64(previewMaxH)/float64(config.Height))
	width := max(1, int(float64(config.Width)*scale+0.5))
	height := max(1, int(float64(config.Height)*scale+0.5))

	small := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.BiLinear.Scale(small, small.Bounds(), photo, photo.Bounds(), draw.Src, nil)

	var out bytes.Buffer
	if err := jpeg.Encode(&out, small, &jpeg.Options{Quality: previewQuality}); err != nil {
		return nil, false
	}
	return out.Bytes(), true
}

// exifOrientation lee la etiqueta de orientación EXIF de un JPEG (1 = normal).
// Muchas cámaras guardan la foto tumbada y anotan aquí cómo enderezarla.
// Las fotos que llegan por WhatsApp ya vienen enderezadas; esto afecta sobre
// todo a fotos enviadas desde el PC tal como salieron de la cámara.
func exifOrientation(data []byte) int {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 1
	}
	// Recorre los bloques de la cabecera del JPEG hasta encontrar el de EXIF.
	for i := 2; i+4 <= len(data); {
		if data[i] != 0xFF {
			return 1
		}
		marker := data[i+1]
		if marker == 0xDA || marker == 0xD9 {
			return 1 // empiezan los datos de la imagen: no hay EXIF
		}
		end := i + 2 + int(binary.BigEndian.Uint16(data[i+2:]))
		if end > len(data) {
			return 1
		}
		if marker == 0xE1 && end-i >= 10 && string(data[i+4:i+10]) == "Exif\x00\x00" {
			return tiffOrientation(data[i+10 : end])
		}
		i = end
	}
	return 1
}

// tiffOrientation busca la etiqueta de orientación (0x0112) en el primer
// directorio de un bloque EXIF, que sigue el formato TIFF.
func tiffOrientation(t []byte) int {
	if len(t) < 8 {
		return 1
	}
	var order binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 1
	}
	dir := int(order.Uint32(t[4:]))
	if dir < 0 || dir+2 > len(t) {
		return 1
	}
	entries := int(order.Uint16(t[dir:]))
	for k := range entries {
		entry := dir + 2 + 12*k
		if entry+12 > len(t) {
			return 1
		}
		if order.Uint16(t[entry:]) == 0x0112 {
			return int(order.Uint16(t[entry+8:]))
		}
	}
	return 1
}
