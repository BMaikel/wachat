// Chats agregados: los únicos cuyos mensajes se guardan y se muestran.
package main

import (
	"context"

	"go.mau.fi/whatsmeow/types"
)

// loadTracked carga en memoria los chats agregados (solo sus identificadores).
func (a *app) loadTracked() error {
	chats, err := a.history.chats()
	if err != nil {
		return err
	}
	for _, c := range chats {
		if jid, err := types.ParseJID(c.JID); err == nil {
			a.tracked[jid.ToNonAD()] = true
		}
	}
	return nil
}

func (a *app) isTracked(chat types.JID) bool {
	a.trackedMu.RLock()
	defer a.trackedMu.RUnlock()
	return a.tracked[chat]
}

// trackedChat indica si un chat está agregado y devuelve el identificador
// con el que se guardó. WhatsApp puede nombrar a la misma persona por su
// número o por un ID interno (@lid), así que se prueban las dos formas.
func (a *app) trackedChat(chat types.JID) (types.JID, bool) {
	chat = chat.ToNonAD()
	if a.isTracked(chat) {
		return chat, true
	}
	if alt := a.altJID(chat); !alt.IsEmpty() && a.isTracked(alt) {
		return alt, true
	}
	return types.JID{}, false
}

// altJID devuelve la otra forma de nombrar a una persona: el número si se
// recibe un ID interno, o el ID interno si se recibe el número. Usa el mapa
// que la librería guarda en la sesión; si no lo conoce, devuelve vacío.
func (a *app) altJID(jid types.JID) types.JID {
	ctx := context.Background()
	var alt types.JID
	var err error
	switch jid.Server {
	case types.HiddenUserServer:
		alt, err = a.client.Store.LIDs.GetPNForLID(ctx, jid)
	case types.DefaultUserServer:
		alt, err = a.client.Store.LIDs.GetLIDForPN(ctx, jid)
	}
	if err != nil {
		return types.JID{}
	}
	return alt.ToNonAD()
}

// parseTracked convierte el identificador que envía la página y comprueba
// que sea un chat agregado.
func (a *app) parseTracked(value string) (types.JID, bool) {
	jid, err := types.ParseJID(value)
	if err != nil {
		return types.JID{}, false
	}
	jid = jid.ToNonAD()
	return jid, a.isTracked(jid)
}

// addChat agrega un chat (persona o grupo) a la lista.
func (a *app) addChat(jid types.JID, name string) error {
	jid = jid.ToNonAD()
	if err := a.history.addChat(jid.String(), name); err != nil {
		return err
	}
	a.trackedMu.Lock()
	a.tracked[jid] = true
	a.trackedMu.Unlock()
	return nil
}

// removeChat quita un chat de la lista. Sus mensajes guardados se conservan
// y vuelven a aparecer si lo agregas de nuevo.
func (a *app) removeChat(jid types.JID) error {
	if err := a.history.removeChat(jid.String()); err != nil {
		return err
	}
	a.trackedMu.Lock()
	delete(a.tracked, jid)
	a.trackedMu.Unlock()
	return nil
}
