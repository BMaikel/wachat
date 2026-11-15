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
	msgColumns = "chat, id, ts, author, text, from_me, kind, file_name, thumb, mime, media"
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
	`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &history{db: db}, nil
}

// chats devuelve los chats agregados, primero el de actividad más reciente.
func (h *history) chats() ([]chatInfo, error) {
	rows, err := h.db.Query(`
		SELECT c.jid, c.name, COALESCE(m.text, ''), COALESCE(m.kind, ''), COALESCE(m.ts, 0)
		FROM chats c
		LEFT JOIN messages m ON m.rowid = (
			SELECT rowid FROM messages WHERE chat = c.jid ORDER BY ts DESC, rowid DESC LIMIT 1
		)
		ORDER BY COALESCE(m.ts, c.added) DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chats := []chatInfo{}
	for rows.Next() {
		var c chatInfo
		if err := rows.Scan(&c.JID, &c.Name, &c.LastText, &c.LastKind, &c.LastTS); err != nil {
			return nil, err
		}
		chats = append(chats, c)
	}
	return chats, rows.Err()
}

// addChat agrega un chat, o actualiza su nombre si ya estaba.
func (h *history) addChat(jid, name string) error {
	_, err := h.db.Exec(
		`INSERT INTO chats (jid, name, added) VALUES (?, ?, ?)
		 ON CONFLICT (jid) DO UPDATE SET name = excluded.name`,
		jid, name, time.Now().Unix(),
	)
	return err
}

// removeChat quita un chat de la lista sin borrar sus mensajes.
func (h *history) removeChat(jid string) error {
	_, err := h.db.Exec(`DELETE FROM chats WHERE jid = ?`, jid)
	return err
}

// save guarda un mensaje. Devuelve false si ya estaba guardado.
func (h *history) save(m chatMsg) (bool, error) {
	media, err := encodeMedia(m.media)
	if err != nil {
		return false, err
	}
	res, err := h.db.Exec(
		`INSERT OR IGNORE INTO messages (`+msgColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		m.Chat, m.ID, m.TS, m.Author, m.Text, m.FromMe, m.Kind, m.FileName, m.Thumb, m.mime, media,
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
	slices.Reverse(msgs) // la consulta los trae del más nuevo al más antiguo
	return msgs, rows.Err()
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
		&m.Kind, &m.FileName, &m.Thumb, &m.mime, &media)
	if err != nil {
		return chatMsg{}, err
	}
	m.media = decodeMedia(m.Kind, media)
	return m, nil
}

// encodeMedia serializa la referencia de descarga para guardarla.
func encodeMedia(media whatsmeow.DownloadableMessage) ([]byte, error) {
	msg, ok := media.(proto.Message)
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