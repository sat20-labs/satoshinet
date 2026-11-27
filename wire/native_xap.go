package wire

import (
	"errors"
	"io"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	xwire "github.com/sat20-labs/xaplib/wire"
)

const (
	nativeXAPBaseMarker = xwire.NativeXAPBaseMarker
	nativeXAPFullMarker = xwire.NativeXAPFullMarker
)

var (
	ErrNotNativeXAPFrame = xwire.ErrNotNativeXAPFrame
	ErrInvalidNativeXAPFrame = xwire.ErrInvalidNativeXAPFrame
	ErrNativeXAPWireDisabled = errors.New("native XAP transaction wire decoder is not enabled")
)

type NativeXAPCoreReader = xwire.NativeXAPCoreReader

// NativeXAPFrame adapts only the host's hash type. Frame data, parsing and
// hashing are owned by xaplib; this conversion does not copy transaction bytes.
type NativeXAPFrame xwire.NativeXAPFrame

func (f *NativeXAPFrame) shared() *xwire.NativeXAPFrame {
	return (*xwire.NativeXAPFrame)(f)
}
func (f *NativeXAPFrame) BaseBytes() []byte { return f.shared().BaseBytes() }
func (f *NativeXAPFrame) FullBytes() []byte { return f.shared().FullBytes() }
func (f *NativeXAPFrame) WitnessBytes() []byte { return f.shared().WitnessBytes() }
func (f *NativeXAPFrame) BaseSize() int { return f.shared().BaseSize() }
func (f *NativeXAPFrame) FullSize() int { return f.shared().FullSize() }
func (f *NativeXAPFrame) WitnessSize() int { return f.shared().WitnessSize() }
func (f *NativeXAPFrame) MatchesFull(raw []byte) bool { return f.shared().MatchesFull(raw) }
func (f *NativeXAPFrame) WriteFull(w io.Writer) error { return f.shared().WriteFull(w) }
func (f *NativeXAPFrame) TxID() chainhash.Hash { return chainhash.Hash(f.shared().TxID()) }
func (f *NativeXAPFrame) WitnessID() chainhash.Hash { return chainhash.Hash(f.shared().WitnessID()) }

func isNativeXAPMarker(b byte) bool { return xwire.IsNativeXAPMarker(b) }

func ReadNativeXAPFrame(r io.Reader, maxBytes int, readCore NativeXAPCoreReader) (*NativeXAPFrame, error) {
	f, err := xwire.ReadNativeXAPFrame(r, maxBytes, readCore)
	return (*NativeXAPFrame)(f), err
}

func ParseNativeXAPFrame(raw []byte, maxBytes int, readCore NativeXAPCoreReader) (*NativeXAPFrame, error) {
	f, err := xwire.ParseNativeXAPFrame(raw, maxBytes, readCore)
	return (*NativeXAPFrame)(f), err
}

func BuildNativeXAPFrame(version int32, core, witness []byte, maxBytes int, readCore NativeXAPCoreReader) (*NativeXAPFrame, error) {
	f, err := xwire.BuildNativeXAPFrame(version, core, witness, maxBytes, readCore)
	return (*NativeXAPFrame)(f), err
}
