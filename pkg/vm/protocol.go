//go:build darwin

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package vm

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// virtio-gpu wire constants (Linux include/uapi/linux/virtio_gpu.h, v6.12).
const (
	virtioGPUCmdGetDisplayInfo        uint32 = 0x0100
	virtioGPUCmdResourceUnref         uint32 = 0x0102
	virtioGPUCmdGetCapsetInfo         uint32 = 0x0108
	virtioGPUCmdGetCapset             uint32 = 0x0109
	virtioGPUCmdResourceCreateBlob    uint32 = 0x010c
	virtioGPUCmdCtxCreate             uint32 = 0x0200
	virtioGPUCmdCtxDestroy            uint32 = 0x0201
	virtioGPUCmdCtxAttachResource     uint32 = 0x0202
	virtioGPUCmdCtxDetachResource     uint32 = 0x0203
	virtioGPUCmdSubmit3D              uint32 = 0x0207
	virtioGPUCmdResourceMapBlob       uint32 = 0x0208
	virtioGPUCmdResourceUnmapBlob     uint32 = 0x0209
	virtioGPURespOkNodata             uint32 = 0x1100
	virtioGPURespOkDisplayInfo        uint32 = 0x1101
	virtioGPURespOkCapsetInfo         uint32 = 0x1102
	virtioGPURespOkCapset             uint32 = 0x1103
	virtioGPURespOkMapInfo            uint32 = 0x1106
	virtioGPURespErrUnspec            uint32 = 0x1200
	virtioGPURespErrOutOfMemory       uint32 = 0x1201
	virtioGPURespErrInvalidResourceID uint32 = 0x1203
	virtioGPURespErrInvalidContextID  uint32 = 0x1204
	virtioGPURespErrInvalidParameter  uint32 = 0x1205

	virtioGPUFlagFence       uint32 = 1 << 0
	virtioGPUFlagInfoRingIdx uint32 = 1 << 1

	// virtioGPUFeatureVirgl is required: it gates CONTEXT_INIT, EXECBUFFER and
	// HOST3D blobs in the Linux driver.
	virtioGPUFeatureVirgl        uint32 = 1 << 0
	virtioGPUFeatureResourceBlob uint32 = 1 << 3
	virtioGPUFeatureContextInit  uint32 = 1 << 4

	virtioGPUBlobMemHost3D     uint32 = 2
	virtioGPUBlobFlagMappable  uint32 = 1 << 0
	virtioGPUMapCacheCached    uint32 = 1
	virtioGPUShmIDHostVisible  uint8  = 1
	virtioGPUControlHeaderSize        = 24

	virtioGPUDeviceID      uint16 = 16
	virtioGPUPCIClassID    uint8  = 0x03
	virtioGPUPCISubclassID uint8  = 0x80
	virtioGPUQueueCount    uint16 = 2
	// virtioGPUDisplayInfoBytes is 16 virtio_gpu_display_one entries, all disabled.
	virtioGPUDisplayInfoBytes = 16 * 24
)

// Metal context protocol v2 (pkg/vm/guest/mtlv/mtlv_proto.h).
const (
	mtlvCapsetID       uint32 = 24
	mtlvCapsetVersion  uint32 = 2
	mtlvMagic          uint32 = 0x4D544C56
	mtlvMaxBuffers     uint32 = 31
	mtlvCapsBytes             = 320
	mtlvStatusSlots    uint32 = 4096
	mtlvStatusSlotSize        = 64

	// Ring 1 queries.
	mtlvOpSetup        uint32 = 1
	mtlvOpLibraryNew   uint32 = 2
	mtlvOpLibraryNames uint32 = 3
	mtlvOpPipelineNew  uint32 = 4
	mtlvOpEventNew     uint32 = 5
	mtlvOpEventQuery   uint32 = 6
	mtlvOpObjectFree   uint32 = 7
	mtlvOpMemoryInfo   uint32 = 8
	mtlvOpMsgBatch     uint32 = 9
	mtlvOpMsgEvents    uint32 = 10

	// Ring 0 command buffer records.
	mtlvOpCommandBufferBegin uint32 = 16
	mtlvOpEncodeCompute      uint32 = 17
	mtlvOpSetPipeline        uint32 = 18
	mtlvOpSetBuffer          uint32 = 19
	mtlvOpSetBytes           uint32 = 20
	mtlvOpSetThreadgroupMem  uint32 = 21
	mtlvOpDispatch           uint32 = 22
	mtlvOpBarrier            uint32 = 23
	mtlvOpEncodeBlit         uint32 = 24
	mtlvOpBlitCopy           uint32 = 25
	mtlvOpBlitFill           uint32 = 26
	mtlvOpEncodeEnd          uint32 = 27
	mtlvOpEventSignal        uint32 = 28
	mtlvOpEventWait          uint32 = 29

	mtlvConstShort uint32 = 1
	mtlvConstInt   uint32 = 2
	mtlvConstBool  uint32 = 3

	mtlvObjectLibrary  uint32 = 1
	mtlvObjectPipeline uint32 = 2
	mtlvObjectEvent    uint32 = 3

	// mtlvReplyHeaderBytes precedes a reply or event blob's payload: seq,
	// error, length, reserved.
	mtlvReplyHeaderBytes = 16
	// mtlvSetBytesMax bounds one SET_BYTES record's inline bytes.
	mtlvSetBytesMax = 4096
	// mtlvStatusMessageBytes is a status slot's failure text, NUL included.
	mtlvStatusMessageBytes = 56
)

// ProtocolError is a guest request the device refuses.
type ProtocolError string

func (e ProtocolError) Error() string { return string(e) }

func protocolErrorf(format string, args ...any) error {
	return ProtocolError(fmt.Sprintf(format, args...))
}

// guestReader is a bounds-checked little-endian reader over a private copy of
// guest bytes.
type guestReader struct {
	data   []byte
	offset int
}

func (r *guestReader) remaining() int { return len(r.data) - r.offset }

func (r *guestReader) take(n int) ([]byte, error) {
	if n < 0 || r.remaining() < n {
		return nil, protocolErrorf("short read: need %d, have %d", n, r.remaining())
	}
	b := r.data[r.offset : r.offset+n]
	r.offset += n
	return b, nil
}

func (r *guestReader) u8() (uint8, error) {
	b, err := r.take(1)
	if err != nil {
		return 0, err
	}
	return b[0], nil
}

func (r *guestReader) u32() (uint32, error) {
	b, err := r.take(4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b), nil
}

func (r *guestReader) u64() (uint64, error) {
	b, err := r.take(8)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b), nil
}

func (r *guestReader) skip(n int) error {
	_, err := r.take(n)
	return err
}

// str reads a u32 length, that many bytes and padding to 4.
func (r *guestReader) str() (string, error) {
	n, err := r.u32()
	if err != nil {
		return "", err
	}
	b, err := r.take(int(n))
	if err != nil {
		return "", err
	}
	if err := r.skip(int((4 - n%4) % 4)); err != nil {
		return "", err
	}
	return string(b), nil
}

// guestWriter builds little-endian device responses.
type guestWriter struct{ data []byte }

func (w *guestWriter) u8(v uint8)   { w.data = append(w.data, v) }
func (w *guestWriter) u32(v uint32) { w.data = binary.LittleEndian.AppendUint32(w.data, v) }
func (w *guestWriter) u64(v uint64) { w.data = binary.LittleEndian.AppendUint64(w.data, v) }
func (w *guestWriter) zeros(n int)  { w.data = append(w.data, make([]byte, n)...) }
func (w *guestWriter) bytes(b []byte) {
	w.data = append(w.data, b...)
}

// controlHeader is virtio_gpu_ctrl_hdr.
type controlHeader struct {
	commandType uint32
	flags       uint32
	fenceID     uint64
	contextID   uint32
	ringIndex   uint8
}

func readControlHeader(r *guestReader) (controlHeader, error) {
	var h controlHeader
	var err error
	if h.commandType, err = r.u32(); err != nil {
		return h, err
	}
	if h.flags, err = r.u32(); err != nil {
		return h, err
	}
	if h.fenceID, err = r.u64(); err != nil {
		return h, err
	}
	if h.contextID, err = r.u32(); err != nil {
		return h, err
	}
	if h.ringIndex, err = r.u8(); err != nil {
		return h, err
	}
	return h, r.skip(3)
}

// responseBytes is the response header for h with responseType, then body.
func (h controlHeader) responseBytes(responseType uint32, body []byte) []byte {
	var w guestWriter
	w.u32(responseType)
	w.u32(h.flags & (virtioGPUFlagFence | virtioGPUFlagInfoRingIdx))
	w.u64(h.fenceID)
	w.u32(h.contextID)
	w.u8(h.ringIndex)
	w.zeros(3)
	w.bytes(body)
	return w.data
}

// fenceRingKey identifies the context ring a fenced command completes on:
// fences on one ring complete in submission order.
func (h controlHeader) fenceRingKey() uint64 {
	ring := uint64(0)
	if h.flags&virtioGPUFlagInfoRingIdx != 0 {
		ring = uint64(h.ringIndex)
	}
	return uint64(h.contextID)<<8 | ring
}

// rangeFits reports whether [offset, offset+length) lies in size bytes,
// without an addition that could overflow.
func rangeFits(offset, length, size uint64) bool {
	return offset <= size && length <= size-offset
}

// guestLogText is s as it may be written to the log: control characters
// escaped and cut at 1,000 runes. Guest-controlled text reaches the log.
func guestLogText(s string) string {
	var b strings.Builder
	n := 0
	total := 0
	for range s {
		total++
	}
	for _, c := range s {
		if n == 1000 {
			fmt.Fprintf(&b, "... (%d more)", total-n)
			return b.String()
		}
		switch {
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c == '\t':
			b.WriteString(`\t`)
		case c < 0x20 || (c >= 0x7f && c <= 0x9f):
			b.WriteString(`\u{` + strconv.FormatInt(int64(c), 16) + `}`)
		default:
			b.WriteRune(c)
		}
		n++
	}
	return b.String()
}

// deviceLogLimiter admits at most perSecond lines a second; the first line of
// a new second reports how many the previous one dropped.
type deviceLogLimiter struct {
	perSecond int
	mu        sync.Mutex
	second    int64
	count     int
	dropped   int
}

func (l *deviceLogLimiter) admit(now time.Time) (admitted bool, droppedBefore int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := now.Unix()
	if s != l.second {
		l.second = s
		l.count = 0
		droppedBefore = l.dropped
		l.dropped = 0
	}
	if l.count >= l.perSecond {
		l.dropped++
		return false, 0
	}
	l.count++
	return true, droppedBefore
}

// deviceLogLine is the line to write for s, or "" when the log is over its
// rate.
func (l *deviceLogLimiter) deviceLogLine(now time.Time, s string) string {
	admitted, dropped := l.admit(now)
	if !admitted {
		return ""
	}
	line := guestLogText(s)
	if dropped > 0 {
		line += fmt.Sprintf(" [%d earlier lines dropped: over %d a second]", dropped, l.perSecond)
	}
	return line
}
