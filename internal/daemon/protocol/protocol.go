// Package protocol implements the wire format used by the official
// CloudSQLite blockcachevfs daemon.
//
// The format is pinned to third_party/cloudsqlite/2026-07-14/src/bcv_int.h and
// bcvutil.c. It is deliberately not JSON and does not carry SQL statements.
package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

type Type uint32

const (
	Hello         Type = 0x01
	HelloReply    Type = 0x02
	Reply         Type = 0x03
	Attach        Type = 0x04
	VTab          Type = 0x05
	VTabReply     Type = 0x06
	Detach        Type = 0x07
	Read          Type = 0x08
	ReadReply     Type = 0x09
	End           Type = 0x0a
	Command       Type = 0x0b
	Pass          Type = 0x0c
	PassReply     Type = 0x0d
	Prefetch      Type = 0x0e
	PrefetchReply Type = 0x0f
)

const (
	CommandPoll   uint32 = 2
	CommandClient uint32 = 3
	AttachSecure  uint32 = 0x0001
	AttachIfNot   uint32 = 0x0002
	LocalKeySize         = 16
	// SQLiteDone is the official terminal status returned when PREFETCH has
	// reached the end of the database; it is not an operational failure.
	SQLiteDone   = 101
	maxFrameSize = 64 << 20
)

type Message struct {
	Type Type
	Body any
}

type HelloBody struct {
	Container string
	Database  string
	Prefetch  uint32
}

type HelloReplyBody struct {
	ErrCode   uint32
	ErrMsg    string
	Storage   string
	Account   string
	Container string
	DBID      uint64
	BlockSize uint32
	Encrypted uint32
}

type ReplyBody struct {
	ErrCode   uint32
	BlockSize uint32
	ErrMsg    string
}

type AttachBody struct {
	Storage   string
	Account   string
	Container string
	Alias     string
	Auth      string
	Flags     uint32
}

type VTabBody struct {
	Name      string
	Container string
	Database  string
	ColUsed   uint32
	Version   uint32
}

type VTabReplyBody struct {
	Data    []byte
	Version uint32
}

type DetachBody struct{ Name string }

type ReadBody struct {
	Block uint32
	MRU   []uint32
	Auth  string
}

type ReadReplyBody struct {
	ErrCode uint32
	ErrMsg  string
	Blocks  []uint32
}

type EndBody struct{ MRU []uint32 }

type CommandBody struct {
	Auth string
	Cmd  uint32
}

type PassBody struct{ Auth string }

type PassReplyBody struct {
	ErrCode uint32
	ErrMsg  string
	Key     [LocalKeySize]byte
}

type PrefetchBody struct {
	Auth     string
	Requests uint32
	Millis   uint32
}

type PrefetchReplyBody struct {
	ErrCode     uint32
	ErrMsg      string
	OnDemand    uint32
	Outstanding uint32
}

func Marshal(m Message) ([]byte, error) {
	b := builder{data: make([]byte, 8)}
	if err := b.body(m.Type, m.Body); err != nil {
		return nil, err
	}
	if len(b.data)-8 > maxFrameSize {
		return nil, errors.New("cloudsqlite protocol: frame too large")
	}
	b.u32At(0, uint32(m.Type))
	b.u32At(4, uint32(len(b.data)-8))
	return b.data, nil
}

func WriteMessage(w io.Writer, m Message) error {
	data, err := Marshal(m)
	if err != nil {
		return err
	}
	return writeFull(w, data)
}

func ReadMessage(r io.Reader) (Message, error) {
	var header [8]byte
	if err := readFull(r, header[:]); err != nil {
		return Message{}, err
	}
	n := binary.BigEndian.Uint32(header[4:])
	if n > maxFrameSize {
		return Message{}, errors.New("cloudsqlite protocol: frame too large")
	}
	body := make([]byte, n)
	if err := readFull(r, body); err != nil {
		return Message{}, err
	}
	return decode(Type(binary.BigEndian.Uint32(header[:4])), body)
}

type builder struct{ data []byte }

func (b *builder) u32(v uint32) {
	var a [4]byte
	binary.BigEndian.PutUint32(a[:], v)
	b.data = append(b.data, a[:]...)
}
func (b *builder) u64(v uint64) {
	var a [8]byte
	binary.BigEndian.PutUint64(a[:], v)
	b.data = append(b.data, a[:]...)
}
func (b *builder) u32At(off int, v uint32) { binary.BigEndian.PutUint32(b.data[off:off+4], v) }
func (b *builder) str(v string)            { b.blob([]byte(v + "\x00")) }
func (b *builder) blob(v []byte)           { b.u32(uint32(len(v))); b.data = append(b.data, v...) }
func (b *builder) array(v []uint32) {
	b.u32(uint32(len(v)))
	var raw [4]byte
	for _, x := range v {
		binary.NativeEndian.PutUint32(raw[:], x)
		b.data = append(b.data, raw[:]...)
	}
}

func (b *builder) body(t Type, body any) error {
	switch t {
	case Hello:
		v, ok := body.(HelloBody)
		if !ok {
			return badBody(t, body)
		}
		b.str(v.Container)
		b.str(v.Database)
		b.u32(v.Prefetch)
	case HelloReply:
		v, ok := body.(HelloReplyBody)
		if !ok {
			return badBody(t, body)
		}
		b.u32(v.ErrCode)
		b.str(v.ErrMsg)
		b.str(v.Storage)
		b.str(v.Account)
		b.str(v.Container)
		b.u64(v.DBID)
		b.u32(v.BlockSize)
		b.u32(v.Encrypted)
	case Reply:
		v, ok := body.(ReplyBody)
		if !ok {
			return badBody(t, body)
		}
		b.u32(v.ErrCode)
		b.u32(v.BlockSize)
		b.str(v.ErrMsg)
	case Attach:
		v, ok := body.(AttachBody)
		if !ok {
			return badBody(t, body)
		}
		b.str(v.Storage)
		b.str(v.Account)
		b.str(v.Container)
		b.str(v.Alias)
		b.str(v.Auth)
		b.u32(v.Flags)
	case VTab:
		v, ok := body.(VTabBody)
		if !ok {
			return badBody(t, body)
		}
		b.str(v.Name)
		b.str(v.Container)
		b.str(v.Database)
		b.u32(v.ColUsed)
		b.u32(v.Version)
	case VTabReply:
		v, ok := body.(VTabReplyBody)
		if !ok {
			return badBody(t, body)
		}
		b.blob(v.Data)
		b.u32(v.Version)
	case Detach:
		v, ok := body.(DetachBody)
		if !ok {
			return badBody(t, body)
		}
		b.str(v.Name)
	case Read:
		v, ok := body.(ReadBody)
		if !ok {
			return badBody(t, body)
		}
		b.u32(v.Block)
		b.array(v.MRU)
		b.str(v.Auth)
	case ReadReply:
		v, ok := body.(ReadReplyBody)
		if !ok {
			return badBody(t, body)
		}
		b.u32(v.ErrCode)
		b.str(v.ErrMsg)
		b.array(v.Blocks)
	case End:
		v, ok := body.(EndBody)
		if !ok {
			return badBody(t, body)
		}
		b.array(v.MRU)
	case Command:
		v, ok := body.(CommandBody)
		if !ok {
			return badBody(t, body)
		}
		b.str(v.Auth)
		b.u32(v.Cmd)
	case Pass:
		v, ok := body.(PassBody)
		if !ok {
			return badBody(t, body)
		}
		b.str(v.Auth)
	case PassReply:
		v, ok := body.(PassReplyBody)
		if !ok {
			return badBody(t, body)
		}
		b.u32(v.ErrCode)
		b.str(v.ErrMsg)
		b.data = append(b.data, v.Key[:]...)
	case Prefetch:
		v, ok := body.(PrefetchBody)
		if !ok {
			return badBody(t, body)
		}
		b.str(v.Auth)
		b.u32(v.Requests)
		b.u32(v.Millis)
	case PrefetchReply:
		v, ok := body.(PrefetchReplyBody)
		if !ok {
			return badBody(t, body)
		}
		b.u32(v.ErrCode)
		b.str(v.ErrMsg)
		b.u32(v.OnDemand)
		b.u32(v.Outstanding)
	default:
		return fmt.Errorf("cloudsqlite protocol: unknown message type 0x%08x", uint32(t))
	}
	return nil
}

type decoder struct {
	data []byte
	off  int
}

func (d *decoder) take(n int) ([]byte, error) {
	if n < 0 || n > len(d.data)-d.off {
		return nil, errors.New("cloudsqlite protocol: truncated body")
	}
	v := d.data[d.off : d.off+n]
	d.off += n
	return v, nil
}
func (d *decoder) u32() (uint32, error) {
	v, e := d.take(4)
	if e != nil {
		return 0, e
	}
	return binary.BigEndian.Uint32(v), nil
}
func (d *decoder) u64() (uint64, error) {
	v, e := d.take(8)
	if e != nil {
		return 0, e
	}
	return binary.BigEndian.Uint64(v), nil
}
func (d *decoder) str() (string, error) {
	v, e := d.blob()
	if e != nil {
		return "", e
	}
	if len(v) > 0 && v[len(v)-1] == 0 {
		v = v[:len(v)-1]
	}
	return string(v), nil
}
func (d *decoder) blob() ([]byte, error) {
	n, e := d.u32()
	if e != nil {
		return nil, e
	}
	if uint64(n) > uint64(len(d.data)-d.off) {
		return nil, errors.New("cloudsqlite protocol: invalid blob length")
	}
	return d.take(int(n))
}
func (d *decoder) array() ([]uint32, error) {
	n, e := d.u32()
	if e != nil {
		return nil, e
	}
	if uint64(n) > uint64((len(d.data)-d.off)/4) {
		return nil, errors.New("cloudsqlite protocol: invalid array length")
	}
	v := make([]uint32, n)
	for i := range v {
		var raw []byte
		raw, e = d.take(4)
		if e != nil {
			return nil, e
		}
		v[i] = binary.NativeEndian.Uint32(raw)
	}
	return v, nil
}

func decode(t Type, data []byte) (Message, error) {
	d := decoder{data: data}
	var body any
	var err error
	switch t {
	case Hello:
		body, err = decodeHello(&d)
	case HelloReply:
		body, err = decodeHelloReply(&d)
	case Reply:
		body, err = decodeReply(&d)
	case Attach:
		body, err = decodeAttach(&d)
	case VTab:
		body, err = decodeVTab(&d)
	case VTabReply:
		body, err = decodeVTabReply(&d)
	case Detach:
		body, err = decodeDetach(&d)
	case Read:
		body, err = decodeRead(&d)
	case ReadReply:
		body, err = decodeReadReply(&d)
	case End:
		body, err = decodeEnd(&d)
	case Command:
		body, err = decodeCommand(&d)
	case Pass:
		body, err = decodePass(&d)
	case PassReply:
		body, err = decodePassReply(&d)
	case Prefetch:
		body, err = decodePrefetch(&d)
	case PrefetchReply:
		body, err = decodePrefetchReply(&d)
	default:
		return Message{}, fmt.Errorf("cloudsqlite protocol: unknown message type 0x%08x", uint32(t))
	}
	if err != nil {
		return Message{}, err
	}
	if d.off != len(data) {
		return Message{}, errors.New("cloudsqlite protocol: trailing body bytes")
	}
	return Message{Type: t, Body: body}, nil
}

func decodeHello(d *decoder) (HelloBody, error) {
	a, e := d.str()
	if e != nil {
		return HelloBody{}, e
	}
	b, e := d.str()
	if e != nil {
		return HelloBody{}, e
	}
	c, e := d.u32()
	return HelloBody{a, b, c}, e
}
func decodeHelloReply(d *decoder) (HelloReplyBody, error) {
	var v HelloReplyBody
	var e error
	if v.ErrCode, e = d.u32(); e != nil {
		return v, e
	}
	if v.ErrMsg, e = d.str(); e != nil {
		return v, e
	}
	if v.Storage, e = d.str(); e != nil {
		return v, e
	}
	if v.Account, e = d.str(); e != nil {
		return v, e
	}
	if v.Container, e = d.str(); e != nil {
		return v, e
	}
	if v.DBID, e = d.u64(); e != nil {
		return v, e
	}
	if v.BlockSize, e = d.u32(); e != nil {
		return v, e
	}
	v.Encrypted, e = d.u32()
	return v, e
}
func decodeReply(d *decoder) (ReplyBody, error) {
	var v ReplyBody
	var e error
	if v.ErrCode, e = d.u32(); e != nil {
		return v, e
	}
	if v.BlockSize, e = d.u32(); e != nil {
		return v, e
	}
	v.ErrMsg, e = d.str()
	return v, e
}
func decodeAttach(d *decoder) (AttachBody, error) {
	var v AttachBody
	var e error
	if v.Storage, e = d.str(); e != nil {
		return v, e
	}
	if v.Account, e = d.str(); e != nil {
		return v, e
	}
	if v.Container, e = d.str(); e != nil {
		return v, e
	}
	if v.Alias, e = d.str(); e != nil {
		return v, e
	}
	if v.Auth, e = d.str(); e != nil {
		return v, e
	}
	v.Flags, e = d.u32()
	return v, e
}
func decodeVTab(d *decoder) (VTabBody, error) {
	var v VTabBody
	var e error
	if v.Name, e = d.str(); e != nil {
		return v, e
	}
	if v.Container, e = d.str(); e != nil {
		return v, e
	}
	if v.Database, e = d.str(); e != nil {
		return v, e
	}
	if v.ColUsed, e = d.u32(); e != nil {
		return v, e
	}
	v.Version, e = d.u32()
	return v, e
}
func decodeVTabReply(d *decoder) (VTabReplyBody, error) {
	var v VTabReplyBody
	var e error
	if v.Data, e = d.blob(); e != nil {
		return v, e
	}
	v.Version, e = d.u32()
	return v, e
}
func decodeDetach(d *decoder) (DetachBody, error) { v, e := d.str(); return DetachBody{v}, e }
func decodeRead(d *decoder) (ReadBody, error) {
	var v ReadBody
	var e error
	if v.Block, e = d.u32(); e != nil {
		return v, e
	}
	if v.MRU, e = d.array(); e != nil {
		return v, e
	}
	v.Auth, e = d.str()
	return v, e
}
func decodeReadReply(d *decoder) (ReadReplyBody, error) {
	var v ReadReplyBody
	var e error
	if v.ErrCode, e = d.u32(); e != nil {
		return v, e
	}
	if v.ErrMsg, e = d.str(); e != nil {
		return v, e
	}
	v.Blocks, e = d.array()
	return v, e
}
func decodeEnd(d *decoder) (EndBody, error) { v, e := d.array(); return EndBody{v}, e }
func decodeCommand(d *decoder) (CommandBody, error) {
	var v CommandBody
	var e error
	if v.Auth, e = d.str(); e != nil {
		return v, e
	}
	v.Cmd, e = d.u32()
	return v, e
}
func decodePass(d *decoder) (PassBody, error) { v, e := d.str(); return PassBody{v}, e }
func decodePassReply(d *decoder) (PassReplyBody, error) {
	var v PassReplyBody
	var e error
	if v.ErrCode, e = d.u32(); e != nil {
		return v, e
	}
	if v.ErrMsg, e = d.str(); e != nil {
		return v, e
	}
	b, e := d.take(LocalKeySize)
	if e == nil {
		copy(v.Key[:], b)
	}
	return v, e
}
func decodePrefetch(d *decoder) (PrefetchBody, error) {
	var v PrefetchBody
	var e error
	if v.Auth, e = d.str(); e != nil {
		return v, e
	}
	if v.Requests, e = d.u32(); e != nil {
		return v, e
	}
	v.Millis, e = d.u32()
	return v, e
}
func decodePrefetchReply(d *decoder) (PrefetchReplyBody, error) {
	var v PrefetchReplyBody
	var e error
	if v.ErrCode, e = d.u32(); e != nil {
		return v, e
	}
	if v.ErrMsg, e = d.str(); e != nil {
		return v, e
	}
	if v.OnDemand, e = d.u32(); e != nil {
		return v, e
	}
	v.Outstanding, e = d.u32()
	return v, e
}

func badBody(t Type, body any) error {
	return fmt.Errorf("cloudsqlite protocol: body %T does not match message 0x%08x", body, uint32(t))
}
func readFull(r io.Reader, p []byte) error {
	for len(p) > 0 {
		n, e := r.Read(p)
		if n > 0 {
			p = p[n:]
		}
		if e != nil {
			if errors.Is(e, io.EOF) && len(p) == 0 {
				return nil
			}
			return e
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	return nil
}
func writeFull(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, e := w.Write(p)
		if n > 0 {
			p = p[n:]
		}
		if e != nil {
			return e
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}
