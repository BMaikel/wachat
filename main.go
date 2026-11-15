// wachat: cliente ligero de WhatsApp para un solo chat.
// Paso 3: elegir el chat y mostrar solo sus mensajes de texto.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
	waLog "go.mau.fi/whatsmeow/util/log"

	_ "modernc.org/sqlite" // driver SQLite en Go puro (se registra como "sqlite")
)

const (
	// Archivo de sesión. Da acceso a tu WhatsApp: nunca lo compartas ni lo subas.
	sessionDSN = "file:session.db?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	// Archivo con el número (o ID de grupo) del único chat que se muestra.
	chatFile = "chat.txt"
)

// app agrupa lo que necesitan los manejadores de eventos.
type app struct {
	client *whatsmeow.Client
	chat   types.JID // el único chat que nos interesa
	hub    *hub      // reparte los mensajes a la página
}

func main() {
	if err := run(); err != nil {
		fmt.Println("Error:", err)
		os.Exit(1)
	}
}

func run() error {
	ctx := context.Background()

	chat, err := loadChat()
	if err != nil {
		return err
	}

	// Solo errores de la librería, sin colores ANSI.
	log := waLog.Stdout("wa", "ERROR", false)

	// Nombre con el que aparece en "Dispositivos vinculados" del móvil.
	store.SetOSInfo("wachat", [3]uint32{0, 1, 0})

	// Abre (o crea) la base de datos de sesión.
	container, err := sqlstore.New(ctx, "sqlite", sessionDSN, log)
	if err != nil {
		return fmt.Errorf("abrir sesión: %w", err)
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		return fmt.Errorf("leer dispositivo: %w", err)
	}

	a := &app{client: whatsmeow.NewClient(device, log), chat: chat, hub: newHub()}
	a.client.ManualHistorySyncDownload = true // no descargar el historial de chats
	a.client.AddEventHandler(a.handleEvent)

	if a.client.Store.ID == nil {
		// Primera vez: vincular con QR. El canal se pide antes de conectar.
		qrChan, err := a.client.GetQRChannel(ctx)
		if err != nil {
			return fmt.Errorf("pedir QR: %w", err)
		}
		if err := a.client.Connect(); err != nil {
			return fmt.Errorf("conectar: %w", err)
		}
		go showQR(qrChan)
	} else if err := a.client.Connect(); err != nil {
		return fmt.Errorf("conectar: %w", err)
	}

	// Servidor de la página, en segundo plano.
	go func() {
		if err := a.serveWeb(); err != nil {
			fmt.Println("Error del servidor web:", err)
		}
	}()
	fmt.Println("Abre http://" + listenAddr + " en Brave.")

	// Mantiene el programa vivo hasta pulsar Ctrl+C.
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	<-stop

	a.client.Disconnect()
	fmt.Println("Desconectado.")
	return nil
}

// loadChat lee chat.txt y devuelve el identificador del chat elegido.
// Acepta un número con código de país (51987654321) o un ID de grupo (...@g.us).
func loadChat() (types.JID, error) {
	data, err := os.ReadFile(chatFile)
	if errors.Is(err, os.ErrNotExist) {
		return types.JID{}, fmt.Errorf("falta %s: créalo con el número del chat, con código de país y sin '+'", chatFile)
	} else if err != nil {
		return types.JID{}, fmt.Errorf("leer %s: %w", chatFile, err)
	}
	text := strings.TrimSpace(string(data))

	// ID completo (por ejemplo, un grupo).
	if strings.Contains(text, "@") {
		return types.ParseJID(text)
	}

	// Número de teléfono: nos quedamos solo con los dígitos.
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1 // descarta espacios, guiones, '+', etc.
	}, text)
	if digits == "" {
		return types.JID{}, fmt.Errorf("%s no contiene un número válido", chatFile)
	}
	return types.NewJID(digits, types.DefaultUserServer), nil
}

// showQR dibuja cada código QR que llega (caducan y se renuevan solos).
func showQR(qrChan <-chan whatsmeow.QRChannelItem) {
	for item := range qrChan {
		if item.Event == "code" {
			fmt.Println("Escanea este QR: WhatsApp > Dispositivos vinculados > Vincular un dispositivo")
			qrterminal.GenerateHalfBlock(item.Code, qrterminal.L, os.Stdout)
		} else {
			// "success", "timeout" o un error de vinculación.
			fmt.Println("Vinculación:", item.Event)
		}
	}
}

// handleEvent recibe todos los eventos de WhatsApp.
func (a *app) handleEvent(evt any) {
	switch e := evt.(type) {
	case *events.Connected:
		fmt.Println("Conectado. Mostrando solo el chat", a.chat.User, "- Ctrl+C para salir.")
	case *events.LoggedOut:
		fmt.Println("Sesión cerrada desde el móvil. Borra session.db y vuelve a vincular.")
	case *events.Message:
		a.handleMessage(e)
	}
}

// handleMessage descarta todo lo que no sea del chat elegido y publica el texto.
func (a *app) handleMessage(e *events.Message) {
	if a.chatID(e.Info) != a.chat {
		return // otro chat: se ignora sin guardar nada
	}

	// El texto llega en un campo u otro según lleve o no formato, links o citas.
	text := e.Message.GetConversation()
	if text == "" {
		text = e.Message.GetExtendedTextMessage().GetText()
	}
	if text == "" {
		if e.Message.GetProtocolMessage() != nil {
			return // mensaje interno del protocolo, no es contenido
		}
		text = "[contenido no textual: llegará en un paso posterior]"
	}

	// El nombre del autor solo hace falta en grupos.
	author := ""
	if e.Info.IsGroup && !e.Info.IsFromMe {
		author = e.Info.PushName
	}

	a.hub.publish(chatMsg{
		ID:     e.Info.ID,
		Time:   e.Info.Timestamp.Format("15:04"),
		Author: author,
		Text:   text,
		FromMe: e.Info.IsFromMe,
	})
}

// sendText envía un texto al chat elegido y lo publica en la página,
// porque WhatsApp no devuelve a este dispositivo sus propios envíos.
func (a *app) sendText(ctx context.Context, text string) error {
	resp, err := a.client.SendMessage(ctx, a.chat, &waE2E.Message{
		Conversation: proto.String(text),
	})
	if err != nil {
		return fmt.Errorf("enviar mensaje: %w", err)
	}
	a.hub.publish(chatMsg{
		ID:     resp.ID,
		Time:   resp.Timestamp.Format("15:04"),
		Text:   text,
		FromMe: true,
	})
	return nil
}

// chatID devuelve el identificador del chat de un mensaje en forma comparable.
// WhatsApp a veces usa un ID interno (@lid) en lugar del número; aquí se
// traduce al número usando el mapa que la librería guarda en la sesión.
func (a *app) chatID(info types.MessageInfo) types.JID {
	chat := info.Chat.ToNonAD()
	if chat.Server == types.HiddenUserServer {
		pn, err := a.client.Store.LIDs.GetPNForLID(context.Background(), chat)
		if err == nil && !pn.IsEmpty() {
			chat = pn.ToNonAD()
		}
	}
	return chat
}