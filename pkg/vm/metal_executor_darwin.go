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
	"math"
	"os"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
	"golang.org/x/sys/unix"
)

// Metal enum values (Metal.framework headers).
const (
	mtlStorageModeShared   = 0
	mtlDispatchTypeSerial  = 0
	mtlDispatchTypeConcur  = 1
	mtlBarrierScopeBuffers = 1
	mtlDataTypeInt         = 29
	mtlDataTypeShort       = 37
	mtlDataTypeBool        = 53
)

var mtlCreateSystemDefaultDevice func() objc.ID

// blobBudget is blob memory and count, held from creation until the blob's
// MTLBuffer is freed: a command buffer still running keeps the buffer after
// the guest unrefs it. The release runs in the buffer's deallocator, on
// whatever thread frees it.
type blobBudget struct {
	mu    sync.Mutex
	bytes uint64
	count int
}

// reserve takes size bytes and one blob, or returns which limit refused it.
func (b *blobBudget) reserve(size uint64, limits deviceLimits) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.count >= limits.MaxBlobs {
		return fmt.Sprintf("blob limit (%d) reached", limits.MaxBlobs)
	}
	if size > limits.MaxBlobBytes-b.bytes {
		return fmt.Sprintf("blob memory limit (%d MiB) reached", limits.MaxBlobBytes>>20)
	}
	b.bytes += size
	b.count++
	return ""
}

func (b *blobBudget) release(size uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bytes -= size
	b.count--
}

// blobResource is a guest blob: host pages wrapped by an MTLBuffer, and
// mapped into the guest's shared memory window when mappable.
type blobResource struct {
	id     uint32
	memory []byte
	size   int
	// buffer is retained until the blob is released and no guest mapping
	// remains.
	buffer objc.ID
	// owner and ownerGeneration identify the creating context: Linux reuses
	// context and resource ids after a reset.
	owner           uint32
	ownerGeneration uint64

	// mapped, with mappedOffset, is the live guest mapping of exactly size
	// bytes. While it is set the pages must not be freed.
	mapped            bool
	mappedOffset      uint64
	mapInFlight       bool
	unmapInFlight     bool
	transitionWaiters []func()
}

// pointer is the blob's host pages, which VZ maps into the guest window.
func (r *blobResource) pointer() unsafe.Pointer {
	return unsafe.Pointer(&r.memory[0]) //nolint:gosec // G103: mmap'd pages, never moved or freed while mapped
}

// sizeBytes is the blob's size as VZ and range checks take it.
func (r *blobResource) sizeBytes() uint64 { return uint64(r.size) } //nolint:gosec // G115: a blob's size is positive

// gpuContext is one guest render-node context.
type gpuContext struct {
	id         uint32
	name       string
	generation uint64
	libraries  map[uint32]objc.ID
	pipelines  map[uint32]objc.ID
	events     map[uint32]objc.ID
	replyBlob  uint32
	statusBlob uint32
	// claimedMtlv is set on the context's first mtlv op.
	claimedMtlv bool
	// commandQueue is this context's own: one context's waiting command
	// buffers never hold up another's.
	commandQueue objc.ID
	inFlight     int
	// waits is the events each in-flight command buffer waits on, so a
	// destroy can release them after the guest freed the event.
	waits           map[uint64][]objc.ID
	submissions     uint64
	compileQueue    dispatchQueue
	pendingCompiles int
}

func (c *gpuContext) objectCount() int {
	return len(c.libraries) + len(c.pipelines) + len(c.events) + c.pendingCompiles
}

// executorStats counts what the device has done, for its summary line.
type executorStats struct {
	submits          int
	dispatches       int
	queries          int
	commandBytes     int
	resourcesCreated int
	bytesAllocated   int
	hostEncodeNanos  int64
}

// metalExecutor is the host side of the Metal context protocol v2
// (pkg/vm/guest/mtlv/mtlv_proto.h). Its state is touched on the device
// queue only; shader compiles run on each context's compile queue and hop
// back.
type metalExecutor struct {
	device      objc.ID
	deviceName  string
	deviceQueue dispatchQueue
	// maxThreadgroupMemory is the device's maxThreadgroupMemoryLength.
	maxThreadgroupMemory uint64
	limits               deviceLimits
	budget               *blobBudget
	pageSize             int
	resources            map[uint32]*blobResource
	contexts             map[uint32]*gpuContext
	lastGen              uint64
	// mtlvOwner is the context holding the mtlv path: a shader can forge a
	// GPU pointer into any buffer of this process, so mtlv contexts are not
	// isolated from each other and only one may use it.
	mtlvOwner    uint32
	hasMtlvOwner bool
	stats        executorStats
	log          func(string)
}

func newMetalExecutor(deviceQueue dispatchQueue, log func(string)) (*metalExecutor, error) {
	metal, err := purego.Dlopen("/System/Library/Frameworks/Metal.framework/Metal", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, err
	}
	purego.RegisterLibFunc(&mtlCreateSystemDefaultDevice, metal, "MTLCreateSystemDefaultDevice")
	device := mtlCreateSystemDefaultDevice()
	if device == 0 {
		return nil, fmt.Errorf("no Metal device")
	}
	recommended := sendUint(device, sel("recommendedMaxWorkingSetSize"))
	return &metalExecutor{
		device:               device,
		deviceName:           goString(sendID(device, sel("name"))),
		deviceQueue:          deviceQueue,
		maxThreadgroupMemory: sendUint(device, sel("maxThreadgroupMemoryLength")),
		limits:               defaultDeviceLimits(recommended),
		budget:               &blobBudget{},
		pageSize:             os.Getpagesize(),
		resources:            map[uint32]*blobResource{},
		contexts:             map[uint32]*gpuContext{},
		log:                  log,
	}, nil
}

func (e *metalExecutor) maxBufferLength() uint64 { return sendUint(e.device, sel("maxBufferLength")) }

// capsData is mtlv_caps for a shared window of shmSize bytes.
func (e *metalExecutor) capsData(shmSize uint64) []byte {
	var w guestWriter
	w.u32(mtlvMagic)
	w.u32(mtlvCapsetVersion)
	w.u64(shmSize)
	w.u32(uint32(e.pageSize)) //nolint:gosec // G115: a page size fits 32 bits
	w.u32(mtlvMaxBuffers)
	name := make([]byte, 128)
	copy(name[:127], e.deviceName)
	w.bytes(name)
	w.u64(e.maxBufferLength())
	w.u64(sendUint(e.device, sel("recommendedMaxWorkingSetSize")))
	w.u64(e.maxThreadgroupMemory)
	if sendBool(e.device, sel("hasUnifiedMemory")) {
		w.u32(1)
	} else {
		w.u32(0)
	}
	w.u32(uint32(sendUint(e.device, sel("location")))) //nolint:gosec // G115: MTLDeviceLocation is a small enum
	var families []int64
	for _, candidate := range gpuFamilyCandidates() {
		if sendBoolWithInt(e.device, sel("supportsFamily:"), candidate) {
			families = append(families, candidate)
		}
	}
	w.u32(uint32(len(families))) //nolint:gosec // G115: at most the 45 candidates probed
	for i := 0; i < 32; i++ {
		if i < len(families) {
			w.u32(uint32(families[i])) //nolint:gosec // G115: MTLGPUFamily values fit 32 bits
		} else {
			w.u32(0)
		}
	}
	w.u32(0)
	return w.data
}

// createResource makes a blob of size bytes owned by context owner.
func (e *metalExecutor) createResource(id uint32, size int, owner uint32) error {
	if _, exists := e.resources[id]; exists {
		return protocolErrorf("resource %d exists", id)
	}
	ctx, ok := e.contexts[owner]
	if !ok {
		return protocolErrorf("blob %d for context %d, which does not exist", id, owner)
	}
	if size <= 0 || size%e.pageSize != 0 {
		return protocolErrorf("size %d not a multiple of %d", size, e.pageSize)
	}
	if refused := e.budget.reserve(uint64(size), e.limits); refused != "" {
		return ProtocolError(refused)
	}
	memory, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_SHARED)
	if err != nil {
		e.budget.release(uint64(size))
		return protocolErrorf("mmap %d failed: %v", size, err)
	}
	budget := e.budget
	deallocator := objc.NewBlock(func(_ objc.Block, _ unsafe.Pointer, length uint64) {
		_ = unix.Munmap(memory)
		budget.release(length)
	})
	defer deallocator.Release()
	//nolint:gosec // G103: mmap'd pages the deallocator unmaps once Metal frees the buffer
	buffer := objc.Send[objc.ID](e.device, sel("newBufferWithBytesNoCopy:length:options:deallocator:"),
		unsafe.Pointer(&memory[0]), uint64(size), uint64(mtlStorageModeShared), deallocator)
	if buffer == 0 {
		_ = unix.Munmap(memory)
		e.budget.release(uint64(size))
		return protocolErrorf("newBufferWithBytesNoCopy failed for %d bytes", size)
	}
	e.resources[id] = &blobResource{
		id: id, memory: memory, size: size, buffer: buffer, owner: owner, ownerGeneration: ctx.generation,
	}
	e.stats.resourcesCreated++
	e.stats.bytesAllocated += size
	return nil
}

func (e *metalExecutor) resource(id uint32) *blobResource { return e.resources[id] }

// removeResource takes the blob out of the table so no new command can
// reference it; the caller frees it once no guest mapping remains.
func (e *metalExecutor) removeResource(id uint32) *blobResource {
	r, ok := e.resources[id]
	if !ok {
		return nil
	}
	delete(e.resources, id)
	return r
}

// takeAllResources empties the table (device reset).
func (e *metalExecutor) takeAllResources() []*blobResource {
	all := make([]*blobResource, 0, len(e.resources))
	for _, r := range e.resources {
		all = append(all, r)
	}
	e.resources = map[uint32]*blobResource{}
	return all
}

// freeResource drops the device's reference to the blob's buffer; the pages
// go when in-flight command buffers release theirs.
func freeResource(r *blobResource) {
	release(r.buffer)
	r.buffer = 0
}

// ownedResource is the blob id if ctx created it: a guest names blobs by
// number, and may only use its own.
func (e *metalExecutor) ownedResource(id uint32, ctx *gpuContext) *blobResource {
	r, ok := e.resources[id]
	if !ok || r.owner != ctx.id || r.ownerGeneration != ctx.generation {
		return nil
	}
	return r
}

func (e *metalExecutor) createContext(id, capset uint32, name string) error {
	if capset != mtlvCapsetID {
		return protocolErrorf("unsupported capset %d", capset)
	}
	if _, exists := e.contexts[id]; exists {
		e.destroyContext(id)
	} else if len(e.contexts) >= e.limits.MaxContexts {
		return protocolErrorf("context limit (%d) reached", e.limits.MaxContexts)
	}
	e.lastGen++
	// Room for the cap plus a few: makeCommandBuffer blocks when the queue is
	// full, which would stall the device queue; the cap is checked first.
	queue := sendIDWithUint(e.device, sel("newCommandQueueWithMaxCommandBufferCount:"),
		uint64(e.limits.MaxInFlightPerContext+8)) //nolint:gosec // G115: a positive configured limit
	e.contexts[id] = &gpuContext{
		id: id, name: name, generation: e.lastGen,
		libraries: map[uint32]objc.ID{}, pipelines: map[uint32]objc.ID{}, events: map[uint32]objc.ID{},
		commandQueue: queue, waits: map[uint64][]objc.ID{},
		compileQueue: newDispatchQueue(fmt.Sprintf("llmkube.vm.compile.%d", id)),
	}
	return nil
}

func (e *metalExecutor) context(id uint32) *gpuContext { return e.contexts[id] }

// claimMtlv latches ctx to the mtlv path, refusing a second mtlv context.
func (e *metalExecutor) claimMtlv(ctx *gpuContext) error {
	if ctx.claimedMtlv {
		return nil
	}
	if e.hasMtlvOwner && e.mtlvOwner != ctx.id {
		if _, alive := e.contexts[e.mtlvOwner]; alive {
			return ProtocolError("another context already uses the mtlv path (one mtlv tenant per device)")
		}
	}
	e.mtlvOwner, e.hasMtlvOwner = ctx.id, true
	ctx.claimedMtlv = true
	return nil
}

func (e *metalExecutor) destroyContext(id uint32) {
	if e.hasMtlvOwner && e.mtlvOwner == id {
		e.hasMtlvOwner = false
	}
	ctx, ok := e.contexts[id]
	if !ok {
		return
	}
	delete(e.contexts, id)
	// Release what its command buffers wait on, so they drain instead of
	// staying on the GPU.
	for _, event := range ctx.events {
		sendVoidUint(event, sel("setSignaledValue:"), ^uint64(0))
	}
	for _, events := range ctx.waits {
		for _, event := range events {
			sendVoidUint(event, sel("setSignaledValue:"), ^uint64(0))
		}
	}
	for _, objects := range []map[uint32]objc.ID{ctx.libraries, ctx.pipelines, ctx.events} {
		for _, object := range objects {
			release(object)
		}
	}
	release(ctx.commandQueue)
}

// reset drops every context; resources are taken separately so mapped
// memory stays alive until it is unmapped.
func (e *metalExecutor) reset() {
	e.hasMtlvOwner = false
	for id := range e.contexts {
		e.destroyContext(id)
	}
}

// publishSeq stores seq at the blob's offset with release ordering: the
// guest polls it, and everything written before must be visible first.
func publishSeq(memory []byte, offset int, seq uint32) {
	word := (*uint32)(unsafe.Pointer(&memory[offset])) //nolint:gosec // G103: a 4-aligned word of the blob
	atomic.StoreUint32(word, seq)
}

func (e *metalExecutor) writeReply(ctx *gpuContext, blobID, seq uint32, status int32, data []byte) {
	if e.contexts[ctx.id] != ctx {
		return
	}
	if blobID == 0 {
		blobID = ctx.replyBlob
	}
	r := e.ownedResource(blobID, ctx)
	if r == nil || r.size < mtlvReplyHeaderBytes {
		return
	}
	n := min(len(data), r.size-mtlvReplyHeaderBytes, math.MaxUint32)
	binary.LittleEndian.PutUint32(r.memory[4:], uint32(status)) //nolint:gosec // G115: the wire carries the int32 bits
	binary.LittleEndian.PutUint32(r.memory[8:], uint32(n))      //nolint:gosec // G115: n is clamped to 32 bits
	copy(r.memory[mtlvReplyHeaderBytes:], data[:n])
	publishSeq(r.memory, 0, seq)
}

func (e *metalExecutor) writeStatus(ctx *gpuContext, seq, slot uint32, failure string) {
	if e.contexts[ctx.id] != ctx {
		return
	}
	r := e.ownedResource(ctx.statusBlob, ctx)
	if r == nil {
		return
	}
	off := int(slot%mtlvStatusSlots) * mtlvStatusSlotSize
	if off+mtlvStatusSlotSize > r.size {
		return
	}
	status := int32(0)
	if failure != "" {
		status = -1
	}
	binary.LittleEndian.PutUint32(r.memory[off+4:], uint32(status))
	message := make([]byte, mtlvStatusMessageBytes)
	copy(message[:mtlvStatusMessageBytes-1], failure)
	copy(r.memory[off+8:], message)
	publishSeq(r.memory, off, seq)
}

// query handles one ring-1 query; done runs on the device queue after the
// reply is written.
func (e *metalExecutor) query(ctx *gpuContext, payload []byte, done func()) {
	e.stats.queries++
	r := guestReader{data: payload}
	var seq uint32
	reply := func(status int32, data []byte) {
		e.writeReply(ctx, 0, seq, status, data)
		done()
	}
	fail := func(message string) {
		e.log(fmt.Sprintf("ctx %d query failed: %s", ctx.id, message))
		reply(-1, append([]byte(message), 0))
	}
	op, err := r.u32()
	if err == nil {
		_, err = r.u32()
	}
	if err == nil {
		seq, err = r.u32()
	}
	if err != nil {
		fail("malformed query: " + err.Error())
		return
	}
	if err := e.serveQuery(ctx, op, &r, reply, fail, done); err != nil {
		fail("malformed query: " + err.Error())
	}
}

//nolint:gocyclo // Dispatch on the Metal context protocol's query ops is inherently branchy.
func (e *metalExecutor) serveQuery(ctx *gpuContext, op uint32, r *guestReader,
	reply func(int32, []byte), fail func(string), done func()) error {
	switch op {
	case mtlvOpMsgBatch:
		fail("the metal-cpp path is not supported; use the mtlv path")
	case mtlvOpMsgEvents:
		done()
	case mtlvOpSetup:
		replyBlob, err := r.u32()
		if err != nil {
			return err
		}
		statusBlob, err := r.u32()
		if err != nil {
			return err
		}
		if e.ownedResource(replyBlob, ctx) == nil || e.ownedResource(statusBlob, ctx) == nil {
			e.log(fmt.Sprintf("ctx %d setup: reply blob %d or status blob %d is not this context's",
				ctx.id, replyBlob, statusBlob))
			done()
			return nil
		}
		ctx.replyBlob, ctx.statusBlob = replyBlob, statusBlob
		reply(0, nil)
	case mtlvOpLibraryNew:
		return e.queryLibraryNew(ctx, r, reply, fail)
	case mtlvOpLibraryNames:
		if err := e.claimMtlv(ctx); err != nil {
			return err
		}
		libraryID, err := r.u32()
		if err != nil {
			return err
		}
		library, ok := ctx.libraries[libraryID]
		if !ok {
			fail(fmt.Sprintf("no library %d", libraryID))
			return nil
		}
		var names []byte
		withAutoreleasePool(func() {
			for _, name := range nsArrayItems(sendID(library, sel("functionNames"))) {
				names = append(append(names, goString(name)...), 0)
			}
		})
		reply(0, names)
	case mtlvOpPipelineNew:
		return e.queryPipelineNew(ctx, r, reply, fail)
	case mtlvOpEventNew:
		if err := e.claimMtlv(ctx); err != nil {
			return err
		}
		eventID, err := r.u32()
		if err != nil {
			return err
		}
		if ctx.objectCount() >= e.limits.MaxObjectsPerContext {
			fail(fmt.Sprintf("object limit (%d) reached", e.limits.MaxObjectsPerContext))
			return nil
		}
		event := sendID(e.device, sel("newSharedEvent"))
		if event == 0 {
			fail("newSharedEvent failed")
			return nil
		}
		release(ctx.events[eventID])
		ctx.events[eventID] = event
		reply(0, nil)
	case mtlvOpEventQuery:
		if err := e.claimMtlv(ctx); err != nil {
			return err
		}
		eventID, err := r.u32()
		if err != nil {
			return err
		}
		event, ok := ctx.events[eventID]
		if !ok {
			fail(fmt.Sprintf("no event %d", eventID))
			return nil
		}
		var w guestWriter
		w.u64(sendUint(event, sel("signaledValue")))
		reply(0, w.data)
	case mtlvOpObjectFree:
		if err := e.claimMtlv(ctx); err != nil {
			return err
		}
		objectType, err := r.u32()
		if err != nil {
			return err
		}
		objectID, err := r.u32()
		if err != nil {
			return err
		}
		var objects map[uint32]objc.ID
		switch objectType {
		case mtlvObjectLibrary:
			objects = ctx.libraries
		case mtlvObjectPipeline:
			objects = ctx.pipelines
		case mtlvObjectEvent:
			objects = ctx.events
		}
		if objects != nil {
			release(objects[objectID])
			delete(objects, objectID)
		}
		reply(0, nil)
	case mtlvOpMemoryInfo:
		var w guestWriter
		w.u64(sendUint(e.device, sel("currentAllocatedSize")))
		w.u64(sendUint(e.device, sel("recommendedMaxWorkingSetSize")))
		reply(0, w.data)
	default:
		fail(fmt.Sprintf("unknown query op %d", op))
	}
	return nil
}

func (e *metalExecutor) queryLibraryNew(ctx *gpuContext, r *guestReader,
	reply func(int32, []byte), fail func(string)) error {
	if err := e.claimMtlv(ctx); err != nil {
		return err
	}
	libraryID, err := r.u32()
	if err != nil {
		return err
	}
	languageVersion, err := r.u32()
	if err != nil {
		return err
	}
	macroCount, err := r.u32()
	if err != nil {
		return err
	}
	macros := map[string]string{}
	for i := uint32(0); i < macroCount; i++ {
		name, err := r.str()
		if err != nil {
			return err
		}
		value, err := r.str()
		if err != nil {
			return err
		}
		if !preprocessorMacroIsSafe(name, value) {
			fail("preprocessor macro refused (identifier names; values without spaces, quotes or control characters)")
			return nil
		}
		macros[name] = value
	}
	source, err := r.str()
	if err != nil {
		return err
	}
	if ctx.objectCount() >= e.limits.MaxObjectsPerContext {
		fail(fmt.Sprintf("object limit (%d) reached", e.limits.MaxObjectsPerContext))
		return nil
	}
	ctx.pendingCompiles++
	ctx.compileQueue.async(func() {
		library, compileError := e.compileLibrary(source, macros, languageVersion)
		e.deviceQueue.async(func() {
			ctx.pendingCompiles--
			if library == 0 {
				fail(fmt.Sprintf("library %d: %s", libraryID, guestSafeDiagnostics(compileError)))
				return
			}
			if e.contexts[ctx.id] != ctx {
				release(library)
				return
			}
			release(ctx.libraries[libraryID])
			ctx.libraries[libraryID] = library
			reply(0, nil)
		})
	})
	return nil
}

// compileLibrary returns a retained MTLLibrary, or 0 and the compiler's
// error text.
func (e *metalExecutor) compileLibrary(source string, macros map[string]string,
	languageVersion uint32) (library objc.ID, compileError string) {
	withAutoreleasePool(func() {
		options := newObject("MTLCompileOptions")
		defer release(options)
		if len(macros) > 0 {
			dictionary := sendID(class("NSMutableDictionary"), sel("dictionary"))
			for name, value := range macros {
				dictionary.Send(sel("setObject:forKey:"), nsString(value), nsString(name))
			}
			sendVoidID(options, sel("setPreprocessorMacros:"), dictionary)
		}
		if languageVersion != 0 {
			sendVoidUint(options, sel("setLanguageVersion:"), uint64(languageVersion))
		}
		var nsError objc.ID
		library = objc.Send[objc.ID](e.device, sel("newLibraryWithSource:options:error:"),
			nsString(source), options, unsafe.Pointer(&nsError)) //nolint:gosec // G103: an NSError out-parameter
		if library == 0 {
			compileError = nsErrorText(nsError)
		}
	})
	return library, compileError
}

func (e *metalExecutor) queryPipelineNew(ctx *gpuContext, r *guestReader,
	reply func(int32, []byte), fail func(string)) error {
	if err := e.claimMtlv(ctx); err != nil {
		return err
	}
	pipelineID, err := r.u32()
	if err != nil {
		return err
	}
	libraryID, err := r.u32()
	if err != nil {
		return err
	}
	constantCount, err := r.u32()
	if err != nil {
		return err
	}
	functionName, err := r.str()
	if err != nil {
		return err
	}
	type functionConstant struct{ index, dataType, value uint32 }
	var constants []functionConstant
	for i := uint32(0); i < constantCount; i++ {
		var c functionConstant
		if c.index, err = r.u32(); err != nil {
			return err
		}
		if c.dataType, err = r.u32(); err != nil {
			return err
		}
		if c.value, err = r.u32(); err != nil {
			return err
		}
		constants = append(constants, c)
	}
	library, ok := ctx.libraries[libraryID]
	if !ok {
		fail(fmt.Sprintf("no library %d", libraryID))
		return nil
	}
	if ctx.objectCount() >= e.limits.MaxObjectsPerContext {
		fail(fmt.Sprintf("object limit (%d) reached", e.limits.MaxObjectsPerContext))
		return nil
	}
	retain(library)
	ctx.pendingCompiles++
	ctx.compileQueue.async(func() {
		var pipeline objc.ID
		var compileError string
		var limits [3]uint32
		withAutoreleasePool(func() {
			defer release(library)
			var function objc.ID
			if len(constants) == 0 {
				function = sendIDWithID(library, sel("newFunctionWithName:"), nsString(functionName))
				if function == 0 {
					compileError = "no function " + functionName
					return
				}
			} else {
				values := newObject("MTLFunctionConstantValues")
				defer release(values)
				for _, c := range constants {
					if c.index >= maxFunctionConstantIndex {
						compileError = fmt.Sprintf("function constant index %d out of range", c.index)
						return
					}
					var dataType uint64
					var storage [4]byte
					switch c.dataType {
					case mtlvConstShort:
						dataType = mtlDataTypeShort
						//nolint:gosec // G115: a short constant is the low 16 bits the guest sends widened
						binary.LittleEndian.PutUint16(storage[:], uint16(c.value))
					case mtlvConstInt:
						dataType = mtlDataTypeInt
						binary.LittleEndian.PutUint32(storage[:], c.value)
					case mtlvConstBool:
						dataType = mtlDataTypeBool
						if c.value != 0 {
							storage[0] = 1
						}
					default:
						compileError = fmt.Sprintf("function constant type %d unknown", c.dataType)
						return
					}
					//nolint:gosec // G103: Metal copies the constant before returning
					values.Send(sel("setConstantValue:type:atIndex:"), unsafe.Pointer(&storage[0]), dataType, uint64(c.index))
				}
				var nsError objc.ID
				function = objc.Send[objc.ID](library, sel("newFunctionWithName:constantValues:error:"),
					nsString(functionName), values, unsafe.Pointer(&nsError)) //nolint:gosec // G103: an NSError out-parameter
				if function == 0 {
					compileError = nsErrorText(nsError)
					return
				}
			}
			defer release(function)
			var nsError objc.ID
			pipeline = objc.Send[objc.ID](e.device, sel("newComputePipelineStateWithFunction:error:"),
				function, unsafe.Pointer(&nsError)) //nolint:gosec // G103: an NSError out-parameter
			if pipeline == 0 {
				compileError = nsErrorText(nsError)
				return
			}
			//nolint:gosec // G115: thread counts and threadgroup memory fit 32 bits
			limits = [3]uint32{
				uint32(sendUint(pipeline, sel("maxTotalThreadsPerThreadgroup"))),
				uint32(sendUint(pipeline, sel("threadExecutionWidth"))),
				uint32(sendUint(pipeline, sel("staticThreadgroupMemoryLength"))),
			}
		})
		e.deviceQueue.async(func() {
			ctx.pendingCompiles--
			if pipeline == 0 {
				fail(fmt.Sprintf("pipeline %s: %s", functionName, guestSafeDiagnostics(compileError)))
				return
			}
			if e.contexts[ctx.id] != ctx {
				release(pipeline)
				return
			}
			release(ctx.pipelines[pipelineID])
			ctx.pipelines[pipelineID] = pipeline
			var w guestWriter
			w.u32(limits[0])
			w.u32(limits[1])
			w.u32(limits[2])
			w.u32(0)
			reply(0, w.data)
		})
	})
	return nil
}
