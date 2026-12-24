// Almacén en disco: guarda los chats agregados y sus mensajes en history.db (SQLite).
package main

import (
	"database/sql"
	"slices"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

const (
	// Contiene tus conversaciones: nunca lo compartas ni lo subas.
	historyDSN = "file:history.db?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	// Columnas de un mensaje, en el orden que usan save y scanMsg.
	msgColumns = "chat, id, ts, author, text, from_me, kind, file_name, thumb, mime, media, quote_author, quote_text, sender, unread, width, height, link_url, link_title, link_desc"
)

// history es el almacén de chats y mensajes en disco.
type history struct {
	db *sql.DB
}

// chatInfo es un chat agregado, con un resumen de su último mensaje.
type chatInfo struct {
	JID      string `json:"jid"`
	Name     string `json:"name"`
	LastText string `json:"lastText"`
	LastKind string `json:"lastKind"`
	LastTS   int64  `json:"lastTs"`
	Unread   int    `json:"unread"`  // mensajes recibidos sin leer
	GapFrom  int64  `json:"gapFrom"` // si no es 0: puede faltar historial desde esa fecha
}

// unreadMsg es un mensaje recibido que aún no se ha marcado como leído.
type unreadMsg struct {
	id     string
	sender string // quién lo escribió
}

// openHistory abre (o crea) la base de datos.
func openHistory() (*history, error) {
	db, err := sql.Open("sqlite", historyDSN)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // una sola conexión: evita bloqueos entre escrituras

	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS messages (
			chat      TEXT    NOT NULL, -- identificador del chat
			id        TEXT    NOT NULL, -- ID del mensaje en WhatsApp
			ts        INTEGER NOT NULL, -- fecha en segundos Unix
			author    TEXT    NOT NULL,
			text      TEXT    NOT NULL,
			from_me   INTEGER NOT NULL,
			kind      TEXT    NOT NULL,
			file_name TEXT    NOT NULL,
			thumb     TEXT    NOT NULL,
			mime      TEXT    NOT NULL,
			media     BLOB,             -- referencia para descargar la multimedia
			PRIMARY KEY (chat, id)
		);
		CREATE INDEX IF NOT EXISTS messages_by_time ON messages (chat, ts);

		CREATE TABLE IF NOT EXISTS chats (
			jid   TEXT    PRIMARY KEY, -- identificador del chat
			name  TEXT    NOT NULL,    -- nombre que se muestra
			added INTEGER NOT NULL     -- cuándo se agregó, en segundos Unix
		);

		CREATE TABLE IF NOT EXISTS reactions (
			chat   TEXT NOT NULL, -- identificador del chat
			msg_id TEXT NOT NULL, -- mensaje al que se reacciona
			sender TEXT NOT NULL, -- quién reacciona
			emoji  TEXT NOT NULL,
			PRIMARY KEY (chat, msg_id, sender)
		);
	`)
	if err == nil {
		err = upgradeSchema(db)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return &history{db: db}, nil
}

// upgradeSchema añade lo que se incorporó después de la primera versión de
// las tablas, para que una base de datos antigua siga sirviendo.
func upgradeSchema(db *sql.DB) error {
	columns := []struct{ table, name, definition string }{
		{"messages", "quote_author", "TEXT NOT NULL DEFAULT ''"},
		{"messages", "quote_text", "TEXT NOT NULL DEFAULT ''"},
		{"messages", "sender", "TEXT NOT NULL DEFAULT ''"},
		{"messages", "unread", "INTEGER NOT NULL DEFAULT 0"},
		{"messages", "width", "INTEGER NOT NULL DEFAULT 0"},
		{"messages", "height", "INTEGER NOT NULL DEFAULT 0"},
		{"messages", "link_url", "TEXT NOT NULL DEFAULT ''"},
		{"messages", "link_title", "TEXT NOT NULL DEFAULT ''"},
		{"messages", "link_desc", "TEXT NOT NULL DEFAULT ''"},
		// Chats quitados: se recuerda cuándo, para saber qué historial falta.
		{"chats", "removed", "INTEGER NOT NULL DEFAULT 0"},  // fecha en que se quitó (0 = en la lista)
		{"chats", "gap_from", "INTEGER NOT NULL DEFAULT 0"}, // puede faltar historial desde esta fecha
	}
	for _, column := range columns {
		var count int
		err := db.QueryRow(
			`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, column.table, column.name,
		).Scan(&count)
		if err != nil {
			return err
		}
		if count > 0 {
			continue // ya existe
		}
		_, err = db.Exec(`ALTER TABLE ` + column.table + ` ADD COLUMN ` + column.name + ` ` + column.definition)
		if err != nil {
			return err
		}
	}
	// Índice pequeño que solo contiene los mensajes sin leer.
	_, err := db.Exec(`CREATE INDEX IF NOT EXISTS messages_unread ON messages (chat) WHERE unread = 1`)
	return err
}

// chats devuelve los chats de la lista, primero el de actividad más reciente.
func (h *history) chats() ([]chatInfo, error) {
	rows, err := h.db.Query(`
		SELECT c.jid, c.name, COALESCE(m.text, ''), COALESCE(m.kind, ''), COALESCE(m.ts, 0),
			(SELECT COUNT(*) FROM messages WHERE chat = c.jid AND unread = 1),
			c.gap_from
		FROM chats c
		LEFT JOIN messages m ON m.rowid = (
			SELECT rowid FROM messages WHERE chat = c.jid ORDER BY ts DESC, rowid DESC LIMIT 1
		)
		WHERE c.removed = 0
		ORDER BY COALESCE(m.ts, c.added) DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chats := []chatInfo{}
	for rows.Next() {
		var c chatInfo
		err := rows.Scan(&c.JID, &c.Name, &c.LastText, &c.LastKind, &c.LastTS, &c.Unread, &c.GapFrom)
		if err != nil {
			return nil, err
		}
		chats = append(chats, c)
	}
	return chats, rows.Err()
}

// addChat pone un chat en la lista, o actualiza su nombre si ya estaba.
// Si el chat se había quitado y tiene mensajes guardados, anota desde cuándo
// puede faltar historial: lo que llegó mientras no estaba en la lista.
func (h *history) addChat(jid, name string) error {
	_, err := h.db.Exec(
		`INSERT INTO chats (jid, name, added) VALUES (?, ?, ?)
		 ON CONFLICT (jid) DO UPDATE SET
			name = excluded.name,
			gap_from = CASE
				WHEN chats.removed > 0 AND chats.gap_from = 0
					AND EXISTS (SELECT 1 FROM messages WHERE chat = chats.jid)
				THEN chats.removed
				ELSE chats.gap_from
			END,
			removed = 0`,
		jid, name, time.Now().Unix(),
	)
	return err
}

// removeChat quita un chat de la lista sin borrar sus mensajes, y anota
// la fecha para poder avisar del hueco si se vuelve a agregar.
func (h *history) removeChat(jid string) error {
	_, err := h.db.Exec(`UPDATE chats SET removed = ? WHERE jid = ?`, time.Now().Unix(), jid)
	return err
}

// gapFrom devuelve desde qué fecha puede faltar historial en un chat (0 = no falta).
func (h *history) gapFrom(chat string) int64 {
	var ts int64
	h.db.QueryRow(`SELECT gap_from FROM chats WHERE jid = ?`, chat).Scan(&ts)
	return ts
}

// clearGap da por resuelto (o ignorado) el hueco de historial de un chat.
func (h *history) clearGap(chat string) error {
	_, err := h.db.Exec(`UPDATE chats SET gap_from = 0 WHERE jid = ?`, chat)
	return err
}

// firstAfter devuelve el mensaje más antiguo de un chat posterior a una fecha.
func (h *history) firstAfter(chat string, ts int64) (chatMsg, bool) {
	row := h.db.QueryRow(
		`SELECT `+msgColumns+` FROM messages WHERE chat = ? AND ts > ? ORDER BY ts ASC, rowid ASC LIMIT 1`,
		chat, ts)
	m, err := scanMsg(row)
	return m, err == nil
}

// save guarda un mensaje. Devuelve false si ya estaba guardado.
func (h *history) save(m chatMsg) (bool, error) {
	media, err := encodeMedia(m)
	if err != nil {
		return false, err
	}
	res, err := h.db.Exec(
		`INSERT OR IGNORE INTO messages (`+msgColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		m.Chat, m.ID, m.TS, m.Author, m.Text, m.FromMe, m.Kind, m.FileName, m.Thumb, m.mime, media,
		m.QuoteAuthor, m.QuoteText, m.sender, m.unread, m.Width, m.Height,
		m.LinkURL, m.LinkTitle, m.LinkDesc,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// recent devuelve los últimos mensajes de un chat, del más antiguo al más nuevo.
func (h *history) recent(chat string, limit int) ([]chatMsg, error) {
	rows, err := h.db.Query(
		`SELECT `+msgColumns+` FROM messages WHERE chat = ? ORDER BY ts DESC, rowid DESC LIMIT ?`,
		chat, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	msgs := []chatMsg{}
	for rows.Next() {
		m, err := scanMsg(rows)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Reverse(msgs) // la consulta los trae del más nuevo al más antiguo

	// Añade a cada mensaje sus reacciones.
	reactions, err := h.chatReactions(chat)
	if err != nil {
		return nil, err
	}
	for i := range msgs {
		msgs[i].Reactions = reactions[msgs[i].ID]
	}
	return msgs, nil
}

// unread devuelve los mensajes recibidos de un chat que siguen sin leer.
func (h *history) unread(chat string) ([]unreadMsg, error) {
	rows, err := h.db.Query(`SELECT id, sender FROM messages WHERE chat = ? AND unread = 1`, chat)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var pending []unreadMsg
	for rows.Next() {
		var m unreadMsg
		if err := rows.Scan(&m.id, &m.sender); err != nil {
			return nil, err
		}
		pending = append(pending, m)
	}
	return pending, rows.Err()
}

// markRead marca como leídos todos los mensajes de un chat.
func (h *history) markRead(chat string) error {
	_, err := h.db.Exec(`UPDATE messages SET unread = 0 WHERE chat = ? AND unread = 1`, chat)
	return err
}

// setReaction guarda la reacción de alguien a un mensaje. Un emoji vacío
// significa que la quitó. Cada persona tiene como mucho una por mensaje.
func (h *history) setReaction(chat, msgID, sender, emoji string) error {
	if emoji == "" {
		_, err := h.db.Exec(
			`DELETE FROM reactions WHERE chat = ? AND msg_id = ? AND sender = ?`, chat, msgID, sender)
		return err
	}
	_, err := h.db.Exec(
		`INSERT INTO reactions (chat, msg_id, sender, emoji) VALUES (?, ?, ?, ?)
		 ON CONFLICT (chat, msg_id, sender) DO UPDATE SET emoji = excluded.emoji`,
		chat, msgID, sender, emoji,
	)
	return err
}

// reactions devuelve los emojis con los que se reaccionó a un mensaje.
func (h *history) reactions(chat, msgID string) ([]string, error) {
	rows, err := h.db.Query(
		`SELECT emoji FROM reactions WHERE chat = ? AND msg_id = ? ORDER BY rowid`, chat, msgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	emojis := []string{}
	for rows.Next() {
		var emoji string
		if err := rows.Scan(&emoji); err != nil {
			return nil, err
		}
		emojis = append(emojis, emoji)
	}
	return emojis, rows.Err()
}

// chatReactions devuelve las reacciones de un chat agrupadas por mensaje.
func (h *history) chatReactions(chat string) (map[string][]string, error) {
	rows, err := h.db.Query(`SELECT msg_id, emoji FROM reactions WHERE chat = ? ORDER BY rowid`, chat)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byMsg := make(map[string][]string)
	for rows.Next() {
		var msgID, emoji string
		if err := rows.Scan(&msgID, &emoji); err != nil {
			return nil, err
		}
		byMsg[msgID] = append(byMsg[msgID], emoji)
	}
	return byMsg, rows.Err()
}

// oldest devuelve el mensaje más antiguo guardado de un chat.
func (h *history) oldest(chat string) (chatMsg, bool) {
	row := h.db.QueryRow(
		`SELECT `+msgColumns+` FROM messages WHERE chat = ? ORDER BY ts ASC, rowid ASC LIMIT 1`, chat)
	m, err := scanMsg(row)
	return m, err == nil
}

// find busca un mensaje por su ID dentro de un chat.
func (h *history) find(chat, id string) (chatMsg, bool) {
	row := h.db.QueryRow(`SELECT `+msgColumns+` FROM messages WHERE chat = ? AND id = ?`, chat, id)
	m, err := scanMsg(row)
	return m, err == nil
}

// scanMsg lee una fila (de Query o de QueryRow) y la convierte en chatMsg.
func scanMsg(row interface{ Scan(...any) error }) (chatMsg, error) {
	var m chatMsg
	var media []byte
	err := row.Scan(&m.Chat, &m.ID, &m.TS, &m.Author, &m.Text, &m.FromMe,
		&m.Kind, &m.FileName, &m.Thumb, &m.mime, &media, &m.QuoteAuthor, &m.QuoteText, &m.sender, &m.unread, &m.Width, &m.Height,
		&m.LinkURL, &m.LinkTitle, &m.LinkDesc)
	if err != nil {
		return chatMsg{}, err
	}
	if m.Kind == "link" {
		m.link = &waE2E.ExtendedTextMessage{}
		if err := proto.Unmarshal(media, m.link); err != nil {
			m.link = nil
		}
		return m, nil
	}
	m.media = decodeMedia(m.Kind, media)
	return m, nil
}

// encodeMedia serializa la referencia de descarga para guardarla.
func encodeMedia(m chatMsg) ([]byte, error) {
	if m.link != nil {
		return proto.Marshal(m.link)
	}
	msg, ok := m.media.(proto.Message)
	if !ok {
		return nil, nil // mensaje sin multimedia
	}
	return proto.Marshal(msg)
}

// decodeMedia reconstruye la referencia de descarga según el tipo de mensaje.
func decodeMedia(kind string, data []byte) whatsmeow.DownloadableMessage {
	if len(data) == 0 {
		return nil
	}
	var msg interface {
		proto.Message
		whatsmeow.DownloadableMessage
	}
	switch kind {
	case "image":
		msg = &waE2E.ImageMessage{}
	case "video", "gif":
		msg = &waE2E.VideoMessage{}
	case "audio":
		msg = &waE2E.AudioMessage{}
	case "sticker":
		msg = &waE2E.StickerMessage{}
	case "document":
		msg = &waE2E.DocumentMessage{}
	default:
		return nil
	}
	if err := proto.Unmarshal(data, msg); err != nil {
		return nil
	}
	return msg
}
