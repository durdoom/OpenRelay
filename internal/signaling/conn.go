package signaling

import "time"

// Message is one inbound connection message: either a JSON envelope or a
// raw binary frame (protocol 2 relay media; see EncodeBinaryRelay).
type Message struct {
	Binary bool
	Env    *Envelope // set when !Binary
	Data   []byte    // raw frame bytes when Binary
}

// Conn abstracts the bidirectional message stream so the hub is testable
// without sockets. Implementations must be safe for one concurrent reader
// and one concurrent writer, like a websocket.Conn.
type Conn interface {
	// Read blocks for the next message: a JSON text frame becomes
	// Message{Env}, a binary frame Message{Binary: true, Data}.
	Read() (*Message, error)
	// WriteEnvelope sends one JSON envelope (text frame).
	WriteEnvelope(*Envelope) error
	// WriteBinary sends one raw binary frame.
	WriteBinary(b []byte) error
	Close() error
}

// deadlineSetter is optionally implemented by transports that support read
// deadlines (the real websocket transport does; test fakes may too).
type deadlineSetter interface {
	SetReadDeadline(time.Time) error
}
