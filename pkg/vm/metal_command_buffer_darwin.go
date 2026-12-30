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
	"time"
	"unsafe"

	"github.com/ebitengine/purego/objc"
)

// commandBufferSelectors are the selectors the replay sends per record,
// resolved once.
var commandBufferSelectors struct {
	once                          bool
	commandBuffer                 objc.SEL
	computeEncoderWithType        objc.SEL
	blitEncoder                   objc.SEL
	setComputePipelineState       objc.SEL
	setBufferOffsetAtIndex        objc.SEL
	setBytesLengthAtIndex         objc.SEL
	setThreadgroupMemoryLength    objc.SEL
	dispatchThreadgroups          objc.SEL
	memoryBarrierWithScope        objc.SEL
	endEncoding                   objc.SEL
	copyBuffer                    objc.SEL
	fillBuffer                    objc.SEL
	encodeSignalEvent             objc.SEL
	encodeWaitForEvent            objc.SEL
	addCompletedHandler           objc.SEL
	commit                        objc.SEL
	commandBufferError            objc.SEL
	maxTotalThreadsPerThreadgroup objc.SEL
}

func resolveCommandBufferSelectors() {
	s := &commandBufferSelectors
	if s.once {
		return
	}
	s.commandBuffer = sel("commandBuffer")
	s.computeEncoderWithType = sel("computeCommandEncoderWithDispatchType:")
	s.blitEncoder = sel("blitCommandEncoder")
	s.setComputePipelineState = sel("setComputePipelineState:")
	s.setBufferOffsetAtIndex = sel("setBuffer:offset:atIndex:")
	s.setBytesLengthAtIndex = sel("setBytes:length:atIndex:")
	s.setThreadgroupMemoryLength = sel("setThreadgroupMemoryLength:atIndex:")
	s.dispatchThreadgroups = sel("dispatchThreadgroups:threadsPerThreadgroup:")
	s.memoryBarrierWithScope = sel("memoryBarrierWithScope:")
	s.endEncoding = sel("endEncoding")
	s.copyBuffer = sel("copyFromBuffer:sourceOffset:toBuffer:destinationOffset:size:")
	s.fillBuffer = sel("fillBuffer:range:value:")
	s.encodeSignalEvent = sel("encodeSignalEvent:value:")
	s.encodeWaitForEvent = sel("encodeWaitForEvent:value:")
	s.addCompletedHandler = sel("addCompletedHandler:")
	s.commit = sel("commit")
	s.commandBufferError = sel("error")
	s.maxTotalThreadsPerThreadgroup = sel("maxTotalThreadsPerThreadgroup")
	s.once = true
}

// commandBufferReplay is the encoder state while one guest command buffer
// is replayed.
type commandBufferReplay struct {
	executor      *metalExecutor
	ctx           *gpuContext
	commandBuffer objc.ID
	compute       objc.ID
	blit          objc.ID
	pipeline      objc.ID
	pipelineMax   uint64
	dispatches    int
	waited        []objc.ID
	seq           uint32
	slot          uint32
}

func (c *commandBufferReplay) endEncoders() {
	s := &commandBufferSelectors
	if c.compute != 0 {
		sendVoid(c.compute, s.endEncoding)
		c.compute = 0
	}
	if c.blit != 0 {
		sendVoid(c.blit, s.endEncoding)
		c.blit = 0
	}
}

// submitCommandBuffer replays one guest command buffer. done runs on the
// device queue after GPU completion and the status slot is written, or at
// once when the buffer is refused.
func (e *metalExecutor) submitCommandBuffer(ctx *gpuContext, payload []byte, done func()) {
	resolveCommandBufferSelectors()
	s := &commandBufferSelectors
	start := time.Now()
	e.stats.submits++
	e.stats.commandBytes += len(payload)
	if ctx.inFlight >= e.limits.MaxInFlightPerContext {
		seq, slot := commandBufferHeader(payload)
		e.writeStatus(ctx, seq, slot,
			fmt.Sprintf("too many outstanding command buffers (%d)", e.limits.MaxInFlightPerContext))
		done()
		return
	}
	commandBuffer := sendID(ctx.commandQueue, s.commandBuffer)
	if commandBuffer == 0 {
		e.log(fmt.Sprintf("ctx %d: commandBuffer failed", ctx.id))
		done()
		return
	}
	replay := &commandBufferReplay{executor: e, ctx: ctx, commandBuffer: commandBuffer}
	failure := replay.encode(payload)
	replay.endEncoders()
	e.stats.dispatches += replay.dispatches
	e.stats.hostEncodeNanos += time.Since(start).Nanoseconds()

	if failure != nil {
		for _, event := range replay.waited {
			release(event)
		}
		e.log(fmt.Sprintf("ctx %d cb %d rejected: %v", ctx.id, replay.seq, failure))
		e.writeStatus(ctx, replay.seq, replay.slot, failure.Error())
		done()
		return
	}
	ctx.inFlight++
	ctx.submissions++
	submission := ctx.submissions
	if len(replay.waited) > 0 {
		ctx.waits[submission] = replay.waited
	}
	seq, slot := replay.seq, replay.slot
	completed := objc.NewBlock(func(_ objc.Block, finished objc.ID) {
		gpuError := nsErrorText(sendID(finished, s.commandBufferError))
		e.deviceQueue.async(func() {
			ctx.inFlight--
			for _, event := range ctx.waits[submission] {
				release(event)
			}
			delete(ctx.waits, submission)
			if gpuError != "" {
				e.log(fmt.Sprintf("ctx %d cb %d GPU error: %s", ctx.id, seq, gpuError))
			}
			e.writeStatus(ctx, seq, slot, gpuError)
			done()
		})
	})
	sendVoidID(commandBuffer, s.addCompletedHandler, objc.ID(completed))
	completed.Release()
	sendVoid(commandBuffer, s.commit)
}

// encode replays payload's records into the command buffer, or returns why
// it refused them.
//
//nolint:gocyclo // Dispatch on the Metal context protocol's record types is inherently branchy.
func (c *commandBufferReplay) encode(payload []byte) error {
	s := &commandBufferSelectors
	e, ctx := c.executor, c.ctx
	n := len(payload)
	u32 := func(at int) uint32 { return binary.LittleEndian.Uint32(payload[at:]) }
	u64 := func(at int) uint64 { return binary.LittleEndian.Uint64(payload[at:]) }
	buffer := func(id uint32, offset uint64) (objc.ID, error) {
		r := e.ownedResource(id, ctx)
		if r == nil {
			return 0, protocolErrorf("resource %d is not this context's", id)
		}
		if offset > r.sizeBytes() {
			return 0, protocolErrorf("offset %d > %d", offset, r.size)
		}
		return r.buffer, nil
	}
	claimed := false
	for off := 0; off+8 <= n; {
		op := u32(off)
		if !claimed && op != mtlvOpCommandBufferBegin {
			if err := e.claimMtlv(ctx); err != nil {
				return err
			}
			claimed = true
		}
		length := int(u32(off + 4))
		if length < 8 || length%4 != 0 || off+length > n {
			return protocolErrorf("bad record len %d op %d", length, op)
		}
		b := off + 8
		body := length - 8
		need := func(k int) error {
			if body < k {
				return protocolErrorf("short op %d", op)
			}
			return nil
		}
		switch op {
		case mtlvOpCommandBufferBegin:
			if err := need(8); err != nil {
				return err
			}
			c.seq, c.slot = u32(b), u32(b+4)
			if !claimed {
				// After the header, so a refusal reaches the guest's own status slot.
				if err := e.claimMtlv(ctx); err != nil {
					return err
				}
				claimed = true
			}
		case mtlvOpEncodeCompute:
			if err := need(4); err != nil {
				return err
			}
			c.endEncoders()
			dispatchType := uint64(mtlDispatchTypeSerial)
			if u32(b) != 0 {
				dispatchType = mtlDispatchTypeConcur
			}
			c.compute = sendIDWithUint(c.commandBuffer, s.computeEncoderWithType, dispatchType)
		case mtlvOpSetPipeline:
			if err := need(4); err != nil {
				return err
			}
			if c.compute == 0 {
				return ProtocolError("no compute encoder")
			}
			pipeline, ok := ctx.pipelines[u32(b)]
			if !ok {
				return protocolErrorf("no pipeline %d", u32(b))
			}
			sendVoidID(c.compute, s.setComputePipelineState, pipeline)
			c.pipeline = pipeline
			c.pipelineMax = sendUint(pipeline, s.maxTotalThreadsPerThreadgroup)
		case mtlvOpSetBuffer:
			if err := need(16); err != nil {
				return err
			}
			if c.compute == 0 {
				return ProtocolError("no compute encoder")
			}
			index := u32(b)
			if index >= mtlvMaxBuffers {
				return protocolErrorf("buffer index %d", index)
			}
			id, offset := u32(b+4), u64(b+8)
			if id == 0 {
				sendVoidIDUintUint(c.compute, s.setBufferOffsetAtIndex, 0, 0, uint64(index))
				break
			}
			mtlBuffer, err := buffer(id, offset)
			if err != nil {
				return err
			}
			sendVoidIDUintUint(c.compute, s.setBufferOffsetAtIndex, mtlBuffer, offset, uint64(index))
		case mtlvOpSetBytes:
			if err := need(8); err != nil {
				return err
			}
			if c.compute == 0 {
				return ProtocolError("no compute encoder")
			}
			index, byteCount := u32(b), int(u32(b+4))
			if index >= mtlvMaxBuffers || byteCount > mtlvSetBytesMax || 8+byteCount > body {
				return protocolErrorf("setBytes %d", byteCount)
			}
			var data unsafe.Pointer
			if byteCount > 0 {
				data = unsafe.Pointer(&payload[b+8]) //nolint:gosec // G103: Metal copies setBytes data before returning
			}
			sendVoidPtrUintUint(c.compute, s.setBytesLengthAtIndex, data, uint64(byteCount), uint64(index))
		case mtlvOpSetThreadgroupMem:
			if err := need(8); err != nil {
				return err
			}
			if c.compute == 0 {
				return ProtocolError("no compute encoder")
			}
			index, byteCount := u32(b), u32(b+4)
			if index >= maxThreadgroupMemoryIndex || byteCount%16 != 0 || uint64(byteCount) > e.maxThreadgroupMemory {
				return protocolErrorf("tg mem index %d length %d", index, byteCount)
			}
			sendVoidUintUint(c.compute, s.setThreadgroupMemoryLength, uint64(byteCount), uint64(index))
		case mtlvOpDispatch:
			if err := need(24); err != nil {
				return err
			}
			if c.compute == 0 || c.pipeline == 0 {
				return ProtocolError("dispatch without pipeline")
			}
			groups := mtlSize{uint64(u32(b)), uint64(u32(b + 4)), uint64(u32(b + 8))}
			threads := mtlSize{uint64(u32(b + 12)), uint64(u32(b + 16)), uint64(u32(b + 20))}
			maxThreads := c.pipelineMax
			if threads.Width < 1 || threads.Height < 1 || threads.Depth < 1 ||
				threads.Width > maxThreads || threads.Height > maxThreads || threads.Depth > maxThreads ||
				threads.Width*threads.Height*threads.Depth > maxThreads {
				return protocolErrorf("threadgroup %dx%dx%d > %d", threads.Width, threads.Height, threads.Depth, maxThreads)
			}
			if groups.Width > 0 && groups.Height > 0 && groups.Depth > 0 {
				sendVoidSizeSize(c.compute, s.dispatchThreadgroups, groups, threads)
			}
			c.dispatches++
		case mtlvOpBarrier:
			if c.compute != 0 {
				sendVoidUint(c.compute, s.memoryBarrierWithScope, mtlBarrierScopeBuffers)
			}
		case mtlvOpEncodeBlit:
			c.endEncoders()
			c.blit = sendID(c.commandBuffer, s.blitEncoder)
		case mtlvOpBlitCopy:
			if err := need(32); err != nil {
				return err
			}
			if c.blit == 0 {
				return ProtocolError("no blit encoder")
			}
			sourceID, destinationID := u32(b), u32(b+4)
			sourceOffset, destinationOffset, size := u64(b+8), u64(b+16), u64(b+24)
			source, destination := e.ownedResource(sourceID, ctx), e.ownedResource(destinationID, ctx)
			if source == nil || destination == nil {
				return protocolErrorf("blit copy: resource %d or %d is not this context's", sourceID, destinationID)
			}
			if !rangeFits(sourceOffset, size, source.sizeBytes()) ||
				!rangeFits(destinationOffset, size, destination.sizeBytes()) {
				return ProtocolError("blit copy out of range")
			}
			if size > 0 {
				sendVoidBlitCopy(c.blit, s.copyBuffer, source.buffer, sourceOffset, destination.buffer, destinationOffset, size)
			}
		case mtlvOpBlitFill:
			if err := need(24); err != nil {
				return err
			}
			if c.blit == 0 {
				return ProtocolError("no blit encoder")
			}
			id, value := u32(b), uint8(u32(b+4)) //nolint:gosec // G115: a fill value is a byte; the guest sends it widened
			offset, length := u64(b+8), u64(b+16)
			target := e.ownedResource(id, ctx)
			if target == nil {
				return protocolErrorf("blit fill: resource %d is not this context's", id)
			}
			if !rangeFits(offset, length, target.sizeBytes()) {
				return ProtocolError("fill out of range")
			}
			if length > 0 {
				sendVoidBlitFill(c.blit, s.fillBuffer, target.buffer, nsRange{offset, length}, value)
			}
		case mtlvOpEncodeEnd:
			c.endEncoders()
		case mtlvOpEventSignal, mtlvOpEventWait:
			if err := need(16); err != nil {
				return err
			}
			event, ok := ctx.events[u32(b)]
			if !ok {
				return protocolErrorf("no event %d", u32(b))
			}
			c.endEncoders()
			if op == mtlvOpEventSignal {
				sendVoidIDUint(c.commandBuffer, s.encodeSignalEvent, event, u64(b+8))
			} else {
				sendVoidIDUint(c.commandBuffer, s.encodeWaitForEvent, event, u64(b+8))
				c.waited = append(c.waited, retain(event))
			}
		default:
			return protocolErrorf("unknown op %d", op)
		}
		off += length
	}
	return nil
}
