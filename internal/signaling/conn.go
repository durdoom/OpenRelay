package signaling

import "time"

// Conn abstracts the bidirectional envelope stream so the hub is testable
// without sockets. Implementations must be safe for one concurrent reader
// and one concurrent writer, like a websocket.Conn.
type Conn interface {
	ReadEnvelope() (*Envelope, error)
	WriteEnvelope(*Envelope) error
	Close() error
}

// deadlineSetter is optionally implemented by transports that support read
// deadlines (the real websocket transport does; test fakes may too).
type deadlineSetter interface {
	SetReadDeadline(time.Time) error
}
