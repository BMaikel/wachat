// wachat: cliente ligero de WhatsApp para un solo chat.
// Paso 2: vincular por QR y guardar la sesión.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"

	_ "modernc.org/sqlite" // driver SQLite en Go puro (se registra como "sqlite")
)

// Archivo de sesión. Da acceso a tu WhatsApp: nunca lo compartas ni lo subas.
const sessionDSN = "file:session.db?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"

func main() {
	if err := run(); err != nil {
		fmt.Println("Error:", err)
		os.Exit(1)
	}
}

func run() error {
	ctx := context.Background()

	// Solo avisos y errores de la librería, sin colores ANSI.
	log := waLog.Stdout("wa", "WARN", false)

	// Nombre con el que aparecerá en "Dispositivos vinculados" del móvil.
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

	client := whatsmeow.NewClient(device, log)
	client.ManualHistorySyncDownload = true // no descargar el historial de chats
	client.AddEventHandler(handleEvent)

	if client.Store.ID == nil {
		// Primera vez: no hay sesión, hay que vincular con QR.
		// El canal de QR debe pedirse antes de conectar.
		qrChan, err := client.GetQRChannel(ctx)
		if err != nil {
			return fmt.Errorf("pedir QR: %w", err)
		}
		if err := client.Connect(); err != nil {
			return fmt.Errorf("conectar: %w", err)
		}
		go showQR(qrChan)
	} else {
		// Ya hay sesión guardada: conexión directa.
		if err := client.Connect(); err != nil {
			return fmt.Errorf("conectar: %w", err)
		}
	}

	// Mantiene el programa vivo hasta pulsar Ctrl+C.
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	<-stop

	client.Disconnect()
	fmt.Println("Desconectado.")
	return nil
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

// handleEvent recibe todos los eventos de WhatsApp. Por ahora solo el estado.
func handleEvent(evt any) {
	switch evt.(type) {
	case *events.Connected:
		fmt.Println("Conectado. Ctrl+C para salir.")
	case *events.LoggedOut:
		fmt.Println("Sesión cerrada desde el móvil. Borra session.db y vuelve a vincular.")
	}
}