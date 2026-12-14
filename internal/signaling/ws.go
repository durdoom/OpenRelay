package signaling

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

const writeWait = 10 * time.Second

// Upgrader upgrades HTTP requests to WebSocket connections. Origin is not an
// authentication mechanism for the signaling endpoint: browsers connect from
// the origin the owner serves (and any future approved origin), while
// non-browser agents send no Origin at all. Access control is device
// authentication (M3).
var Upgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin:     func(*http.Request) bool { return true },
}

// WSConn adapts a gorilla websocket to the Conn interface.
type WSConn struct {
	c *websocket.Conn
}

// NewWSConn wraps an existing websocket connection.
func NewWSConn(c *websocket.Conn) *WSConn { return &WSConn{c: c} }

// Upgrade performs the WebSocket handshake and returns the wrapped connection.
func Upgrade(w http.ResponseWriter, r *http.Request) (*WSConn, error) {
	c, err := Upgrader.Upgrade(w, r, nil)
	if err != nil {
		return nil, err
	}
	return &WSConn{c: c}, nil
}

// Read reads one message, enforcing the size cap on both frame kinds.
func (w *WSConn) Read() (*Message, error) {
	w.c.SetReadLimit(MaxMessageBytes)
	mt, data, err := w.c.ReadMessage()
	if err != nil {
		return nil, err
	}
	if mt == websocket.BinaryMessage {
		return &Message{Binary: true, Data: data}, nil
	}
	var e Envelope
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, err
	}
	return &Message{Env: &e}, nil
}

// WriteEnvelope writes one JSON envelope with a write deadline.
func (w *WSConn) WriteEnvelope(e *Envelope) error {
	_ = w.c.SetWriteDeadline(time.Now().Add(writeWait))
	return w.c.WriteJSON(e)
}

// WriteBinary writes one raw binary frame with a write deadline.
func (w *WSConn) WriteBinary(b []byte) error {
	_ = w.c.SetWriteDeadline(time.Now().Add(writeWait))
	return w.c.WriteMessage(websocket.BinaryMessage, b)
}

// SetReadDeadline adjusts the read deadline (used for the hello timeout).
func (w *WSConn) SetReadDeadline(t time.Time) error { return w.c.SetReadDeadline(t) }

// Close closes the underlying connection.
func (w *WSConn) Close() error { return w.c.Close() }
