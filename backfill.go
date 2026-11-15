// Mensajes antiguos a demanda: se piden al móvil solo para un chat concreto.
package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

// Mensajes que se piden al móvil cada vez (la cantidad que recomienda la librería).
const backfillCount = 50

// historyUpdate avisa a la página de que llegaron mensajes antiguos de un chat.
type historyUpdate struct {
	Chat  string `json:"chat"`
	Count int    `json:"count"` // cuántos mensajes nuevos se guardaron
}

// requestHistory pide al móvil los mensajes anteriores al más antiguo que
// hay guardado de un chat. La respuesta llega más tarde, por handleBackfill.
func (a *app) requestHistory(ctx context.Context, chat types.JID) error {
	oldest, ok := a.history.oldest(chat.String())
	if !ok {
		return errors.New("hace falta al menos un mensaje en el chat para pedir los anteriores")
	}
	// La petición es "dame lo anterior a este mensaje": se identifica con su
	// chat, su ID, quién lo envió y su fecha.
	anchor := &types.MessageInfo{
		MessageSource: types.MessageSource{Chat: chat, IsFromMe: oldest.FromMe},
		ID:            oldest.ID,
		Timestamp:     time.Unix(oldest.TS, 0),
	}
	request := a.client.BuildHistorySyncRequest(anchor, backfillCount)
	if _, err := a.client.SendPeerMessage(ctx, request); err != nil {
		return fmt.Errorf("pedir historial al móvil: %w", err)
	}
	return nil
}

// handleBackfill procesa la respuesta del móvil a una petición de historial.
// Solo atiende respuestas a demanda: el historial general que WhatsApp
// ofrece al vincular se sigue ignorando.
func (a *app) handleBackfill(notification *waE2E.HistorySyncNotification) {
	if notification.GetSyncType() != waE2E.HistorySyncType_ON_DEMAND {
		return
	}
	data, err := a.client.DownloadHistorySync(context.Background(), notification, false)
	if err != nil {
		fmt.Println("Error descargando historial:", err)
		return
	}

	for _, conversation := range data.GetConversations() {
		jid, err := types.ParseJID(conversation.GetID())
		if err != nil {
			continue
		}
		chat, ok := a.trackedChat(jid)
		if !ok {
			continue // por si el móvil incluye un chat no agregado
		}

		saved := 0
		for _, item := range conversation.GetMessages() {
			// Convierte el formato de historial al mismo evento que un mensaje en vivo.
			e, err := a.client.ParseWebMessage(jid, item.GetMessage())
			if err != nil {
				continue
			}
			msg, ok := a.buildMsg(e, chat.String())
			if !ok {
				continue
			}
			msg.unread = false // son mensajes antiguos: no cuentan como sin leer
			if isNew, err := a.history.save(msg); err == nil && isNew {
				saved++
			}
		}
		a.hub.publish("history", historyUpdate{Chat: chat.String(), Count: saved})
	}
}
