// Historial en disco: guarda los mensajes en history.db (SQLite).
package main

import (
	"database/sql"
	"errors"
	"slices"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

const (
	// Contiene tus conversaciones: nunca lo compartas ni lo subas.
	historyDSN = "file:history.db?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	// Columnas de un mensaje, en el orden que usan save y scanMsg.
	msgColumns = "id, ts, author, text, from_me, kind, file_name, thumb, mime, media"
)

// history es el almacén de mensajes en disco.
type history struct {
	db *sql.DB
}

// openHistory abre (o crea) la base de datos del historial.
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
	`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &history{db: db}, nil
}

// save guarda un mensaje. Devuelve false si ya estaba guardado.
func (h *history) save(chat string, m chatMsg) (bool, error) {
	media, err := encodeMedia(m.media)
	if err != nil {
		return false, err
	}
	res, err := h.db.Exec(
		`INSERT OR IGNORE INTO messages (chat, `+msgColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		chat, m.ID, m.TS, m.Author, m.Text, m.FromMe, m.Kind, m.FileName, m.Thumb, m.mime, media,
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

	var msgs []chatMsg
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
	if errors.Is(err, sql.ErrNoRows) || err != nil {
		return chatMsg{}, false
	}
	return m, true
}

// scanMsg lee una fila (de Query o de QueryRow) y la convierte en chatMsg.
func scanMsg(row interface{ Scan(...any) error }) (chatMsg, error) {
	var m chatMsg
	var media []byte
	err := row.Scan(&m.ID, &m.TS, &m.Author, &m.Text, &m.FromMe,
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