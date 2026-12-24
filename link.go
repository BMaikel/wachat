// Tarjetas de enlaces: título, descripción e imagen de la web enlazada.
//
// En los mensajes recibidos, todo viene dentro del propio mensaje: lo preparó
// quien lo envió, así que aquí no se visita ninguna web. Solo al ENVIAR un
// enlace se visita la página para preparar su tarjeta, como hace WhatsApp.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	_ "image/gif" // formatos de imagen que se saben leer
	"image/jpeg"
	_ "image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
	"google.golang.org/protobuf/proto"
)

const (
	linkTimeout   = 6 * time.Second // si la web tarda más, se envía sin tarjeta
	maxLinkPage   = 2 << 20         // parte de la página que se lee como mucho: 2 MB
	maxLinkImage  = 5 << 20         // tamaño máximo de la imagen: 5 MB
	maxLinkPixels = 16_000_000      // y en píxeles, para no gastar RAM al abrirla
	maxLinkTitle  = 200             // caracteres
	maxLinkDesc   = 300
)

// ---------- Enlaces recibidos ----------

// setLink rellena la tarjeta a partir de un mensaje de texto, si la trae.
func (c *chatMsg) setLink(m *waE2E.ExtendedTextMessage) {
	matched := m.GetMatchedText()
	hasImage := len(m.GetJPEGThumbnail()) > 0 || m.GetThumbnailDirectPath() != ""
	if matched == "" || (m.GetTitle() == "" && !hasImage) {
		return
	}
	// La tarjeta debe llevar al mismo sitio que el enlace escrito en el
	// mensaje: así nadie puede disfrazar una dirección con otra.
	if !strings.Contains(m.GetText(), matched) {
		return
	}
	address := cleanURL(matched)
	if address == "" {
		return
	}

	c.Kind = "link"
	c.LinkURL = address
	c.LinkTitle = shorten(m.GetTitle(), maxLinkTitle)
	c.LinkDesc = shorten(m.GetDescription(), maxLinkDesc)
	c.Thumb = base64.StdEncoding.EncodeToString(m.GetJPEGThumbnail())
	if m.GetThumbnailDirectPath() != "" {
		// Hay además una imagen nítida, que se descarga al acercarse a ella.
		c.Width, c.Height = int(m.GetThumbnailWidth()), int(m.GetThumbnailHeight())
		c.link = &waE2E.ExtendedTextMessage{
			ThumbnailDirectPath: m.ThumbnailDirectPath,
			ThumbnailSHA256:     m.ThumbnailSHA256,
			ThumbnailEncSHA256:  m.ThumbnailEncSHA256,
			MediaKey:            m.MediaKey,
		}
	}
}

// cleanURL normaliza una dirección y descarta lo que no sea una web.
func cleanURL(address string) string {
	if !strings.Contains(address, "://") {
		address = "https://" + address // "ejemplo.com/algo" también es un enlace
	}
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return u.String()
}

// shorten deja un texto en una sola línea y lo recorta si es muy largo.
func shorten(text string, limit int) string {
	runes := []rune(strings.Join(strings.Fields(text), " "))
	if len(runes) > limit {
		return strings.TrimSpace(string(runes[:limit])) + "…"
	}
	return string(runes)
}

// ---------- Enlaces enviados ----------

// linkCard es la tarjeta preparada para un enlace que se va a enviar.
type linkCard struct {
	matched string // el enlace tal como aparece en el texto
	title   string
	desc    string
	small   []byte // miniatura que viaja dentro del mensaje
	large   []byte // imagen nítida, que se sube aparte
	width   int    // tamaño de la imagen nítida
	height  int
}

var linkPattern = regexp.MustCompile(`https?://\S+`)

// firstLink devuelve el primer enlace de un texto, sin la puntuación final.
func firstLink(text string) string {
	return strings.TrimRight(linkPattern.FindString(text), `.,;:!?)]}>"'»`)
}

// buildLinkCard visita el primer enlace del texto y prepara su tarjeta.
// Devuelve nil si no hay enlace o la web no da información: el mensaje se
// envía entonces como texto normal.
func buildLinkCard(ctx context.Context, text string) *linkCard {
	matched := firstLink(text)
	if matched == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, linkTimeout)
	defer cancel()

	card, imageURL, err := fetchPage(ctx, matched)
	if err != nil || card.title == "" {
		return nil
	}
	if imageURL != "" {
		// Sin imagen la tarjeta sigue siendo útil, así que un fallo no importa.
		if data, _, err := fetch(ctx, imageURL, maxLinkImage); err == nil {
			card.setImage(data)
		}
	}
	return card
}

// fetchPage lee el título, la descripción y la dirección de la imagen, que
// las webs declaran en etiquetas <meta property="og:...">.
func fetchPage(ctx context.Context, address string) (card *linkCard, imageURL string, err error) {
	data, resp, err := fetch(ctx, address, maxLinkPage)
	if err != nil {
		return nil, "", err
	}
	contentType := resp.Header.Get("Content-Type")
	if !strings.Contains(contentType, "html") {
		return nil, "", errors.New("no es una página web")
	}
	// Convierte a UTF-8 las páginas con otra codificación.
	reader, err := charset.NewReader(bytes.NewReader(data), contentType)
	if err != nil {
		return nil, "", err
	}

	meta := make(map[string]string)
	pageTitle := ""
	tokens := html.NewTokenizer(reader)
	for {
		kind := tokens.Next()
		if kind == html.ErrorToken {
			break // fin de la página
		}
		if kind != html.StartTagToken && kind != html.SelfClosingTagToken {
			continue
		}
		switch tag := tokens.Token(); tag.Data {
		case "title":
			if pageTitle == "" && tokens.Next() == html.TextToken {
				pageTitle = tokens.Token().Data
			}
		case "meta":
			var name, content string
			for _, attr := range tag.Attr {
				switch attr.Key {
				case "property", "name":
					name = strings.ToLower(attr.Val)
				case "content":
					content = attr.Val
				}
			}
			if meta[name] == "" {
				meta[name] = content
			}
		}
	}

	card = &linkCard{
		matched: address,
		title:   shorten(firstOf(meta["og:title"], meta["twitter:title"], pageTitle), maxLinkTitle),
		desc:    shorten(firstOf(meta["og:description"], meta["description"]), maxLinkDesc),
	}
	// La dirección de la imagen puede ser relativa a la página.
	if raw := firstOf(meta["og:image"], meta["og:image:url"], meta["twitter:image"]); raw != "" {
		if u, err := resp.Request.URL.Parse(raw); err == nil {
			imageURL = u.String()
		}
	}
	return card, imageURL, nil
}

// setImage prepara las dos versiones de la imagen de la tarjeta.
func (c *linkCard) setImage(data []byte) {
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width*config.Height > maxLinkPixels {
		return
	}
	photo, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return
	}
	c.large, c.width, c.height = resizeJPEG(photo, previewMaxW, previewMaxH, previewQuality)
	c.small, _, _ = resizeJPEG(photo, 192, 192, 60)
}

// resizeJPEG reduce una imagen hasta que quepa en el tamaño dado y la
// convierte a JPEG, con fondo blanco si tenía transparencia.
func resizeJPEG(photo image.Image, maxW, maxH, quality int) (data []byte, width, height int) {
	size := photo.Bounds().Size()
	if size.X == 0 || size.Y == 0 {
		return nil, 0, 0
	}
	scale := min(1, float64(maxW)/float64(size.X), float64(maxH)/float64(size.Y))
	width = max(1, int(float64(size.X)*scale+0.5))
	height = max(1, int(float64(size.Y)*scale+0.5))

	out := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(out, out.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.BiLinear.Scale(out, out.Bounds(), photo, photo.Bounds(), draw.Over, nil)

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, out, &jpeg.Options{Quality: quality}); err != nil {
		return nil, 0, 0
	}
	return buf.Bytes(), width, height
}

// message crea el mensaje de WhatsApp con la tarjeta y sube la imagen nítida.
func (c *linkCard) message(ctx context.Context, client *whatsmeow.Client, text string) *waE2E.ExtendedTextMessage {
	m := &waE2E.ExtendedTextMessage{
		Text:          proto.String(text),
		MatchedText:   proto.String(c.matched),
		Title:         proto.String(c.title),
		Description:   optional(c.desc),
		JPEGThumbnail: c.small,
	}
	if c.large == nil {
		return m
	}
	// Si la subida falla, el otro lado verá al menos la miniatura.
	if up, err := client.Upload(ctx, c.large, whatsmeow.MediaLinkThumbnail); err == nil {
		m.ThumbnailDirectPath = proto.String(up.DirectPath)
		m.ThumbnailSHA256 = up.FileSHA256
		m.ThumbnailEncSHA256 = up.FileEncSHA256
		m.MediaKey = up.MediaKey
		m.MediaKeyTimestamp = proto.Int64(time.Now().Unix())
		m.ThumbnailWidth = proto.Uint32(uint32(c.width))
		m.ThumbnailHeight = proto.Uint32(uint32(c.height))
	}
	return m
}

// ---------- Descarga ----------

// linkClient visita las webs enlazadas. Solo se conecta a direcciones
// públicas: un enlace no puede usarse para curiosear en tu red local.
var linkClient = &http.Client{
	Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: linkTimeout, Control: publicOnly}).DialContext,
		TLSHandshakeTimeout:   linkTimeout,
		ResponseHeaderTimeout: linkTimeout,
		ForceAttemptHTTP2:     true,
		DisableKeepAlives:     true, // no deja conexiones abiertas ocupando memoria
	},
}

// publicOnly se comprueba con la dirección IP definitiva, justo antes de
// conectar, así que también cubre las redirecciones.
func publicOnly(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return errors.New("dirección no pública")
	}
	return nil
}

// fetch descarga una dirección, leyendo como mucho limit bytes.
func fetch(ctx context.Context, address string, limit int64) ([]byte, *http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; wachat; link preview)")
	req.Header.Set("Accept-Language", "es,en;q=0.8")
	resp, err := linkClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, errors.New("respuesta " + resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	return data, resp, err
}

// firstOf devuelve el primer texto que no esté vacío.
func firstOf(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
