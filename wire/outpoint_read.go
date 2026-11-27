package wire

import "io"

// ReadOutPoint reads the standard protocol encoding written by WriteOutPoint.
func ReadOutPoint(r io.Reader, pver uint32, version int32, op *OutPoint) error {
	buf := binarySerializer.Borrow()
	defer binarySerializer.Return(buf)
	return readOutPointBuf(r, pver, version, op, buf)
}
