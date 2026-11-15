// Buscador: encuentra contactos y grupos por nombre para agregarlos.
package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

const (
	maxResults = 30               // resultados que se envían a la página
	groupsTTL  = 10 * time.Minute // cada cuánto se vuelve a pedir la lista de grupos
)

// searchResult es un contacto o grupo encontrado.
type searchResult struct {
	JID   string `json:"jid"`
	Name  string `json:"name"`
	Group bool   `json:"group"`
}

// groupCache guarda los nombres de tus grupos para no pedirlos en cada búsqueda.
type groupCache struct {
	mu      sync.Mutex
	list    []searchResult
	fetched time.Time
}

// get devuelve la lista de grupos, pidiéndola a WhatsApp si está caducada.
func (g *groupCache) get(ctx context.Context, client *whatsmeow.Client) []searchResult {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.list != nil && time.Since(g.fetched) < groupsTTL {
		return g.list
	}
	groups, err := client.GetJoinedGroups(ctx)
	if err != nil {
		return g.list // sin conexión: se usa la lista anterior, si la hay
	}
	g.list = make([]searchResult, 0, len(groups))
	for _, group := range groups {
		g.list = append(g.list, searchResult{JID: group.JID.String(), Name: group.Name, Group: true})
	}
	g.fetched = time.Now()
	return g.list
}

// search busca contactos y grupos cuyo nombre contenga el texto.
// Si el texto es un número de teléfono, también lo ofrece directamente.
func (a *app) search(ctx context.Context, query string) []searchResult {
	results := []searchResult{}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return results
	}

	seen := make(map[string]bool) // evita repetir a quien aparece por número y por ID interno
	add := func(r searchResult) {
		if !seen[r.JID] {
			seen[r.JID] = true
			results = append(results, r)
		}
	}

	// Contactos guardados en la sesión (solo nombres, no mensajes).
	contacts, err := a.client.Store.Contacts.GetAllContacts(ctx)
	if err != nil {
		fmt.Println("Error leyendo contactos:", err)
	}
	for jid, info := range contacts {
		isPerson := jid.Server == types.DefaultUserServer || jid.Server == types.HiddenUserServer
		name := contactName(info)
		if isPerson && name != "" && strings.Contains(strings.ToLower(name), q) {
			add(searchResult{JID: a.preferPhone(jid).String(), Name: name})
		}
	}

	// Grupos a los que perteneces.
	for _, group := range a.groups.get(ctx, a.client) {
		if strings.Contains(strings.ToLower(group.Name), q) {
			add(group)
		}
	}

	slices.SortFunc(results, func(x, y searchResult) int {
		return strings.Compare(strings.ToLower(x.Name), strings.ToLower(y.Name))
	})
	if len(results) > maxResults {
		results = results[:maxResults]
	}

	// Número escrito a mano: permite agregar a alguien que no está en contactos.
	if digits := onlyDigits(query); len(digits) >= 8 {
		jid := types.NewJID(digits, types.DefaultUserServer).String()
		if !seen[jid] {
			results = append([]searchResult{{JID: jid, Name: "+" + digits}}, results...)
		}
	}
	return results
}

// contactName elige el mejor nombre disponible de un contacto.
func contactName(info types.ContactInfo) string {
	for _, name := range []string{info.FullName, info.FirstName, info.BusinessName, info.PushName} {
		if name != "" {
			return name
		}
	}
	return ""
}

// preferPhone devuelve el identificador por número si se conoce.
func (a *app) preferPhone(jid types.JID) types.JID {
	if jid.Server == types.HiddenUserServer {
		if phone := a.altJID(jid); !phone.IsEmpty() {
			return phone
		}
	}
	return jid.ToNonAD()
}

// onlyDigits se queda con los dígitos de un texto (quita '+', espacios, guiones).
func onlyDigits(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, text)
}
