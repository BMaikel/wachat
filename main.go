// wachat: cliente ligero de WhatsApp. Solo sigue los chats que tú agregas.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	_ "modernc.org/sqlite" // driver SQLite en Go puro (se registra como "sqlite")
)

const (
	// Archivo de sesión. Da acceso a tu WhatsApp: nunca lo compartas ni lo subas.
	sessionDSN = "file:session.db?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	// Nombre con el que se guardan tus propias reacciones, las envíes desde
	// aquí o desde el móvil, para que cuenten como una sola persona.
	reactionFromMe = "me"
	// Como el programa no tiene consola, los avisos y errores van a este archivo.
	logFile = "wachat.log"
	// Espera entre intentos de conexión cuando no hay internet al arrancar.
	retryDelay = 10 * time.Second
	// Tiempo máximo de la puesta al día con lo que llegó con wachat cerrado,
	// por si WhatsApp no avisara de que terminó.
	syncTimeout = 3 * time.Minute
)

// app agrupa lo que necesitan los manejadores de eventos y el servidor web.
type app struct {
	client    *whatsmeow.Client
	hub       *hub       // reparte los avisos en vivo a la página
	history   *history   // mensajes y chats guardados en disco
	downloads sync.Mutex // hace las descargas de multimedia de una en una
	avatars   sync.Mutex // hace las descargas de fotos de perfil de una en una
	previews  sync.Mutex // crea las vistas previas de fotos de una en una
	groups    groupCache // nombres de tus grupos, para el buscador
	status    status     // estado de la conexión, para mostrarlo en la página

	trackedMu sync.RWMutex
	tracked   map[types.JID]bool // chats agregados: los únicos que se guardan

	gapMu      sync.Mutex
	gapPending map[string]bool // chats con una petición de relleno de hueco en curso

	settingsMu sync.Mutex // protege settings.json y la imagen de fondo

	syncMu    sync.Mutex
	syncing   bool        // recibiendo lo que llegó mientras wachat estaba cerrado
	syncTimer *time.Timer // da la puesta al día por terminada si se alarga

	quit     chan struct{} // se cierra cuando la página pide salir
	quitOnce sync.Once
}

func main() {
	if err := run(); err != nil {
		fmt.Println("Error:", err) // va a wachat.log
		os.Exit(1)
	}
}

func run() error {
	// Trabaja siempre en la carpeta del .exe, se abra desde donde se abra,
	// para que la sesión y el historial estén siempre en el mismo sitio.
	if exe, err := os.Executable(); err == nil {
		os.Chdir(filepath.Dir(exe))
	}

	// Reserva el puerto de la página. Si está ocupado es que wachat ya está
	// abierto: basta con mostrar la página y terminar.
	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		openBrowser()
		return nil
	}
	defer listener.Close()

	// Límite de memoria orientativo: al acercarse, Go limpia más a menudo y
	// devuelve antes a Windows la memoria que ya no usa. No es un tope duro.
	debug.SetMemoryLimit(64 << 20) // 64 MB

	// Sin consola no hay dónde escribir: la salida se redirige a un archivo.
	// El archivo queda abierto hasta que el programa termina.
	if file, err := os.Create(logFile); err == nil {
		os.Stdout, os.Stderr = file, file
	}

	ctx := context.Background()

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

	hist, err := openHistory()
	if err != nil {
		return fmt.Errorf("abrir historial: %w", err)
	}
	defer hist.db.Close()

	a := &app{
		client:  whatsmeow.NewClient(device, log),
		hub:     newHub(),
		history: hist,
		tracked: make(map[types.JID]bool),
		quit:    make(chan struct{}),

		gapPending: make(map[string]bool),
	}
	if err := a.loadTracked(); err != nil {
		return fmt.Errorf("leer chats: %w", err)
	}
	a.client.ManualHistorySyncDownload = true // no descargar el historial de chats
	a.client.AddEventHandler(a.handleEvent)

	// La página arranca antes de conectar, porque es ella la que muestra el
	// código QR y el estado de la conexión.
	go func() {
		if err := a.serveWeb(listener); err != nil {
			fmt.Println("Error del servidor web:", err)
		}
	}()
	openBrowser()

	if a.client.Store.ID == nil {
		// Primera vez: vincular con QR. El canal se pide antes de conectar.
		qrChan, err := a.client.GetQRChannel(ctx)
		if err != nil {
			return fmt.Errorf("pedir QR: %w", err)
		}
		go a.showQR(qrChan)
	}
	go a.connect()

	// Espera a que la página pida salir (o a Ctrl+C si se ejecuta en consola).
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	select {
	case <-stop:
	case <-a.quit:
	}

	a.client.Disconnect()
	return nil
}

// connect conecta con WhatsApp. Si falla (por ejemplo, sin internet al
// arrancar), lo reintenta cada cierto tiempo. Una vez conectado, la propia
// librería se encarga de reconectar si la conexión se corta.
func (a *app) connect() {
	for {
		err := a.client.Connect()
		if err == nil || errors.Is(err, whatsmeow.ErrAlreadyConnected) {
			return
		}
		fmt.Println("No se pudo conectar, se reintentará:", err)
		time.Sleep(retryDelay)
	}
}

// showQR pasa a la página cada código QR que llega (caducan y se renuevan solos).
func (a *app) showQR(qrChan <-chan whatsmeow.QRChannelItem) {
	for item := range qrChan {
		switch item.Event {
		case "code":
			a.status.set(a.hub, stateQR, item.Code)
		case "success":
			a.status.set(a.hub, stateConnecting, "")
		default: // "timeout" o un error de vinculación
			fmt.Println("Vinculación:", item.Event)
			a.status.set(a.hub, stateQRExpired, "")
		}
	}
}

// handleEvent recibe todos los eventos de WhatsApp.
func (a *app) handleEvent(evt any) {
	switch e := evt.(type) {
	case *events.Connected:
		if !a.isSyncing() {
			a.status.set(a.hub, stateConnected, "")
		}
	case *events.Disconnected:
		a.endSync() // si se corta a mitad, la página recarga lo que se alcanzó a recibir
		a.status.set(a.hub, stateConnecting, "")
	case *events.OfflineSyncPreview:
		// Al conectar, WhatsApp avisa de cuántos mensajes se acumularon
		// mientras wachat estaba cerrado, y luego los envía uno a uno.
		if e.Messages > 0 {
			a.startSync(e.Total)
		}
	case *events.OfflineSyncCompleted:
		a.endSync()
	case *events.LoggedOut:
		a.status.set(a.hub, stateLoggedOut, "")
	case *events.Message:
		// La respuesta a una petición de historial llega como un mensaje
		// interno de tu propio móvil, no como mensaje de un chat.
		notification := e.Message.GetProtocolMessage().GetHistorySyncNotification()
		if e.Info.IsFromMe && notification != nil {
			go a.handleBackfill(notification)
			return
		}
		a.handleMessage(e)
	case *events.Receipt:
		a.handleReceipt(e)
	}
}

// handleMessage descarta todo lo que no sea de un chat agregado y guarda el resto.
func (a *app) handleMessage(e *events.Message) {
	chat, ok := a.trackedChat(e.Info.Chat)
	if !ok {
		return // chat no agregado: se ignora sin guardar nada
	}
	if reaction := e.Message.GetReactionMessage(); reaction != nil {
		a.handleReaction(chat.String(), e, reaction)
		return
	}
	if msg, ok := a.buildMsg(e, chat.String()); ok {
		if a.isSyncing() {
			// Mensajes acumulados: se guardan sin enviarlos a la página uno a
			// uno. Al terminar la puesta al día, la página recarga de una vez.
			if _, err := a.history.save(msg); err != nil {
				fmt.Println("Error guardando mensaje:", err)
			}
			return
		}
		a.addMessage(msg)
	}
}

// startSync empieza la puesta al día con lo que llegó mientras wachat estaba
// cerrado. Durante ella los mensajes se guardan sin mostrarse uno a uno.
func (a *app) startSync(pending int) {
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	a.syncing = true
	if a.syncTimer != nil {
		a.syncTimer.Stop()
	}
	a.syncTimer = time.AfterFunc(syncTimeout, a.endSync)
	a.status.setSyncing(a.hub, pending)
}

// endSync termina la puesta al día y avisa a la página para que recargue
// la lista de chats y el chat abierto de una sola vez.
func (a *app) endSync() {
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	if !a.syncing {
		return
	}
	a.syncing = false
	if a.syncTimer != nil {
		a.syncTimer.Stop()
		a.syncTimer = nil
	}
	state := stateConnecting
	if a.client.IsConnected() {
		state = stateConnected
	}
	a.status.set(a.hub, state, "")
	a.hub.publish("synced", struct{}{})
}

func (a *app) isSyncing() bool {
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	return a.syncing
}

// buildMsg convierte un mensaje de WhatsApp y completa los nombres que
// dependen de tus contactos: el autor de la cita y, en grupos, el del mensaje.
func (a *app) buildMsg(e *events.Message, chat string) (chatMsg, bool) {
	msg, ok := newChatMsg(e, chat)
	if !ok {
		return chatMsg{}, false
	}
	msg.QuoteAuthor = a.displayName(msg.quoteFrom)
	// Los mensajes del historial no traen el nombre visible de quien escribe.
	if msg.Author == "" && e.Info.IsGroup && !e.Info.IsFromMe {
		msg.Author = a.displayName(msg.sender)
	}
	return msg, true
}

// handleReceipt atiende los avisos de lectura. Solo interesa uno: el que
// indica que leíste un chat desde el móvil u otro dispositivo, para quitar
// aquí también la marca de no leído.
func (a *app) handleReceipt(e *events.Receipt) {
	isRead := e.Type == types.ReceiptTypeRead || e.Type == types.ReceiptTypeReadSelf
	if !e.IsFromMe || !isRead {
		return
	}
	chat, ok := a.trackedChat(e.Chat)
	if !ok {
		return
	}
	if err := a.history.markRead(chat.String()); err != nil {
		fmt.Println("Error marcando como leído:", err)
		return
	}
	a.hub.publish("read", readUpdate{Chat: chat.String()})
}

// markChatRead envía a WhatsApp el aviso de lectura (doble check azul) de
// los mensajes pendientes de un chat y los marca como leídos en el disco.
func (a *app) markChatRead(ctx context.Context, chat types.JID) error {
	pending, err := a.history.unread(chat.String())
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}

	// WhatsApp pide un aviso por autor, así que se agrupan los mensajes
	// (en un chat individual solo hay un autor).
	bySender := make(map[string][]types.MessageID)
	for _, m := range pending {
		bySender[m.sender] = append(bySender[m.sender], m.id)
	}
	for sender, ids := range bySender {
		author, _ := types.ParseJID(sender) // vacío si no se guardó: válido fuera de grupos
		if err := a.client.MarkRead(ctx, ids, time.Now(), chat, author); err != nil {
			return fmt.Errorf("avisar de lectura: %w", err)
		}
	}

	if err := a.history.markRead(chat.String()); err != nil {
		return err
	}
	a.hub.publish("read", readUpdate{Chat: chat.String()})
	return nil
}

// handleReaction guarda una reacción recibida (o su retirada).
func (a *app) handleReaction(chat string, e *events.Message, reaction *waE2E.ReactionMessage) {
	sender := e.Info.Sender.ToNonAD().String()
	if e.Info.IsFromMe {
		sender = reactionFromMe
	}
	a.saveReaction(chat, reaction.GetKey().GetID(), sender, reaction.GetText())
}

// saveReaction guarda una reacción y avisa a la página con la lista
// actualizada de reacciones de ese mensaje.
func (a *app) saveReaction(chat, msgID, sender, emoji string) {
	if err := a.history.setReaction(chat, msgID, sender, emoji); err != nil {
		fmt.Println("Error guardando reacción:", err)
		return
	}
	emojis, err := a.history.reactions(chat, msgID)
	if err != nil {
		fmt.Println("Error leyendo reacciones:", err)
		return
	}
	a.hub.publish("reaction", reactionUpdate{Chat: chat, ID: msgID, Reactions: emojis})
}

// ownID devuelve tu propio identificador de WhatsApp.
func (a *app) ownID() types.JID {
	return a.client.Store.GetJID().ToNonAD()
}

// senderOf devuelve quién escribió un mensaje guardado. WhatsApp lo exige
// para responder o reaccionar a ese mensaje.
func (a *app) senderOf(chat types.JID, m chatMsg) (types.JID, error) {
	switch {
	case m.sender != "":
		return types.ParseJID(m.sender)
	case m.FromMe:
		return a.ownID(), nil
	case chat.Server != types.GroupServer:
		return chat, nil // en un chat individual, el otro autor es el contacto
	}
	// Mensajes de grupo guardados antes de que se registrara el autor.
	return types.JID{}, errors.New("este mensaje de grupo es anterior a esta versión y no guarda su autor")
}

// displayName devuelve un nombre para mostrar a partir de un identificador:
// "Tú" si eres tú, el nombre del contacto si se conoce o, si no, su número.
func (a *app) displayName(id string) string {
	jid, err := types.ParseJID(id)
	if err != nil || jid.User == "" {
		return ""
	}
	jid = jid.ToNonAD()
	if jid.User == a.client.Store.GetJID().User || jid.User == a.client.Store.GetLID().User {
		return "Tú"
	}
	if info, err := a.client.Store.Contacts.GetContact(context.Background(), jid); err == nil {
		if name := contactName(info); name != "" {
			return name
		}
	}
	if phone := a.preferPhone(jid); phone.Server == types.DefaultUserServer {
		return "+" + phone.User
	}
	return ""
}

// addMessage guarda un mensaje en el historial y lo muestra en la página.
func (a *app) addMessage(m chatMsg) {
	isNew, err := a.history.save(m)
	if err != nil {
		fmt.Println("Error guardando mensaje:", err)
	} else if !isNew {
		return // WhatsApp lo reenvió: ya estaba guardado y mostrado
	}
	a.hub.publish("message", m)
}

// sendText envía un texto a un chat y lo publica en la página, porque
// WhatsApp no devuelve a este dispositivo sus propios envíos.
// Si replyTo no está vacío, el texto se envía como respuesta a ese mensaje.
func (a *app) sendText(ctx context.Context, chat types.JID, text, replyTo string) error {
	out := chatMsg{
		Chat:   chat.String(),
		Text:   text,
		FromMe: true,
		sender: a.ownID().String(),
	}

	// Si el texto lleva un enlace, se prepara su tarjeta (título e imagen).
	var body *waE2E.ExtendedTextMessage
	card := buildLinkCard(ctx, text)
	if card != nil {
		body = card.message(ctx, a.client, text)
		out.setLink(body)
	}

	if replyTo != "" {
		quoted, ok := a.history.find(chat.String(), replyTo)
		if !ok {
			return errors.New("no se encontró el mensaje al que respondes")
		}
		author, err := a.senderOf(chat, quoted)
		if err != nil {
			return err
		}
		// Una respuesta lleva el ID del mensaje citado, su autor y un resumen
		// que el otro lado muestra en el recuadro de la cita.
		summary := quoted.summary()
		if body == nil {
			body = &waE2E.ExtendedTextMessage{Text: proto.String(text)}
		}
		body.ContextInfo = &waE2E.ContextInfo{
			StanzaID:      proto.String(quoted.ID),
			Participant:   proto.String(author.String()),
			QuotedMessage: &waE2E.Message{Conversation: proto.String(summary)},
		}
		out.QuoteText = summary
		out.QuoteAuthor = a.displayName(author.String())
	}

	// Texto sin más: el formato simple. Con tarjeta o cita: el extendido.
	msg := &waE2E.Message{Conversation: proto.String(text)}
	if body != nil {
		msg = &waE2E.Message{ExtendedTextMessage: body}
	}
	resp, err := a.client.SendMessage(ctx, chat, msg)
	if err != nil {
		return fmt.Errorf("enviar mensaje: %w", err)
	}
	out.ID, out.TS = resp.ID, resp.Timestamp.Unix()
	a.addMessage(out)
	return nil
}

// sendReaction reacciona a un mensaje con un emoji. Un emoji vacío quita
// tu reacción.
func (a *app) sendReaction(ctx context.Context, chat types.JID, msgID, emoji string) error {
	target, ok := a.history.find(chat.String(), msgID)
	if !ok {
		return errors.New("no se encontró el mensaje")
	}
	author, err := a.senderOf(chat, target)
	if err != nil {
		return err
	}
	reaction := a.client.BuildReaction(chat, author, msgID, emoji)
	if _, err := a.client.SendMessage(ctx, chat, reaction); err != nil {
		return fmt.Errorf("enviar reacción: %w", err)
	}
	a.saveReaction(chat.String(), msgID, reactionFromMe, emoji)
	return nil
}
