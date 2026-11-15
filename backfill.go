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

// requestHistory pide al móvil mensajes anteriores a uno ya guardado.
// La respuesta llega más tarde, por handleBackfill. Hay dos usos:
//   - fillGap = false: ir más atrás, desde el mensaje más antiguo guardado.
//   - fillGap = true: rellenar el hueco que dejó quitar el chat de la lista,
//     desde el primer mensaje que llegó después de volver a agregarlo.
func (a *app) requestHistory(ctx context.Context, chat types.JID, fillGap bool) error {
	key := chat.String()
	var anchor chatMsg
	var ok bool
	if fillGap {
		anchor, ok = a.history.firstAfter(key, a.history.gapFrom(key))
		if !ok {
			return errors.New("aún no ha llegado ningún mensaje nuevo a este chat; cuando llegue uno se podrá recuperar lo anterior")
		}
	} else {
		anchor, ok = a.history.oldest(key)
		if !ok {
			return errors.New("hace falta al menos un mensaje en el chat para pedir los anteriores")
		}
	}

	// La petición es "dame lo anterior a este mensaje": se identifica con su
	// chat, su ID, quién lo envió y su fecha.
	info := &types.MessageInfo{
		MessageSource: types.MessageSource{Chat: chat, IsFromMe: anchor.FromMe},
		ID:            anchor.ID,
		Timestamp:     time.Unix(anchor.TS, 0),
	}
	request := a.client.BuildHistorySyncRequest(info, backfillCount)
	if _, err := a.client.SendPeerMessage(ctx, request); err != nil {
		return fmt.Errorf("pedir historial al móvil: %w", err)
	}
	if fillGap {
		a.setGapPending(key, true)
	}
	return nil
}

// setGapPending anota (o borra) que hay una petición de relleno de hueco en
// curso para un chat, para saber interpretar la respuesta cuando llegue.
func (a *app) setGapPending(chat string, pending bool) {
	a.gapMu.Lock()
	defer a.gapMu.Unlock()
	if pending {
		a.gapPending[chat] = true
	} else {
		delete(a.gapPending, chat)
	}
}

// takeGapPending indica si había una petición de relleno en curso y la da por atendida.
func (a *app) takeGapPending(chat string) bool {
	a.gapMu.Lock()
	defer a.gapMu.Unlock()
	pending := a.gapPending[chat]
	delete(a.gapPending, chat)
	return pending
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
		key := chat.String()

		saved := 0
		oldest := int64(0) // fecha del mensaje más antiguo de la respuesta
		for _, item := range conversation.GetMessages() {
			// Convierte el formato de historial al mismo evento que un mensaje en vivo.
			e, err := a.client.ParseWebMessage(jid, item.GetMessage())
			if err != nil {
				continue
			}
			msg, ok := a.buildMsg(e, key)
			if !ok {
				continue
			}
			if oldest == 0 || msg.TS < oldest {
				oldest = msg.TS
			}
			msg.unread = false // son mensajes antiguos: no cuentan como sin leer
			if isNew, err := a.history.save(msg); err == nil && isNew {
				saved++
			}
		}

		// Si era un relleno de hueco, el hueco queda cerrado cuando la
		// respuesta ya alcanza lo que había antes de quitar el chat, o
		// cuando no trae nada que no estuviera guardado.
		if a.takeGapPending(key) {
			if gap := a.history.gapFrom(key); gap > 0 && (saved == 0 || oldest <= gap) {
				a.history.clearGap(key)
			}
		}
		a.hub.publish("history", historyUpdate{Chat: key, Count: saved})
	}
}