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
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// Frameworks pkg/vm calls, loaded once.
var (
	frameworksOnce sync.Once
	frameworksErr  error

	libSystem      uintptr
	libObjC        uintptr
	objcMsgSendPtr uintptr
)

func loadFrameworks() error {
	frameworksOnce.Do(func() {
		for _, path := range []string{
			"/System/Library/Frameworks/Foundation.framework/Foundation",
			"/System/Library/Frameworks/Metal.framework/Metal",
			"/System/Library/Frameworks/Virtualization.framework/Virtualization",
		} {
			if _, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL); err != nil {
				frameworksErr = fmt.Errorf("load %s: %w", path, err)
				return
			}
		}
		var err error
		if libSystem, err = purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL); err != nil {
			frameworksErr = err
			return
		}
		if libObjC, err = purego.Dlopen("/usr/lib/libobjc.A.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL); err != nil {
			frameworksErr = err
			return
		}
		if objcMsgSendPtr, err = purego.Dlsym(libObjC, "objc_msgSend"); err != nil {
			frameworksErr = err
			return
		}
		purego.RegisterLibFunc(&dispatchQueueCreate, libSystem, "dispatch_queue_create")
		purego.RegisterLibFunc(&dispatchAsyncF, libSystem, "dispatch_async_f")
		purego.RegisterLibFunc(&dispatchSyncF, libSystem, "dispatch_sync_f")
		purego.RegisterLibFunc(&objcAutoreleasePoolPush, libObjC, "objc_autoreleasePoolPush")
		purego.RegisterLibFunc(&objcAutoreleasePoolPop, libObjC, "objc_autoreleasePoolPop")
		purego.RegisterLibFunc(&objcRetain, libObjC, "objc_retain")
		purego.RegisterLibFunc(&objcRelease, libObjC, "objc_release")
		registerMessageSenders()
		dispatchTrampoline = purego.NewCallback(runDispatchedWork)
	})
	return frameworksErr
}

var (
	objcAutoreleasePoolPush func() uintptr
	objcAutoreleasePoolPop  func(uintptr)
	objcRetain              func(objc.ID) objc.ID
	objcRelease             func(objc.ID)
)

// Typed objc_msgSend signatures, registered once: purego's generic Send
// reflects on every call, and the command buffer replay calls these per
// record.
var (
	sendID           func(objc.ID, objc.SEL) objc.ID
	sendIDWithID     func(objc.ID, objc.SEL, objc.ID) objc.ID
	sendIDWithUint   func(objc.ID, objc.SEL, uint64) objc.ID
	sendVoid         func(objc.ID, objc.SEL)
	sendVoidID       func(objc.ID, objc.SEL, objc.ID)
	sendVoidUint     func(objc.ID, objc.SEL, uint64)
	sendVoidUintUint func(objc.ID, objc.SEL, uint64, uint64)
	sendVoidIDUint   func(objc.ID, objc.SEL, objc.ID, uint64)
	// sendVoidIDUintUint is setBuffer:offset:atIndex:.
	sendVoidIDUintUint func(objc.ID, objc.SEL, objc.ID, uint64, uint64)
	// sendVoidPtrUintUint is setBytes:length:atIndex:.
	sendVoidPtrUintUint func(objc.ID, objc.SEL, unsafe.Pointer, uint64, uint64)
	// sendVoidSizeSize is dispatchThreadgroups:threadsPerThreadgroup:.
	sendVoidSizeSize func(objc.ID, objc.SEL, mtlSize, mtlSize)
	// sendVoidBlitCopy is copyFromBuffer:sourceOffset:toBuffer:destinationOffset:size:.
	sendVoidBlitCopy func(objc.ID, objc.SEL, objc.ID, uint64, objc.ID, uint64, uint64)
	// sendVoidBlitFill is fillBuffer:range:value:.
	sendVoidBlitFill func(objc.ID, objc.SEL, objc.ID, nsRange, uint8)
	sendUint         func(objc.ID, objc.SEL) uint64
	sendBool         func(objc.ID, objc.SEL) bool
	sendBoolWithInt  func(objc.ID, objc.SEL, int64) bool
	sendUint32       func(objc.ID, objc.SEL) uint32
	sendUint16       func(objc.ID, objc.SEL) uint16
	sendUint8        func(objc.ID, objc.SEL) uint8
)

func registerMessageSenders() {
	for _, fn := range []any{
		&sendID, &sendIDWithID, &sendIDWithUint, &sendVoid, &sendVoidID, &sendVoidUint, &sendVoidUintUint,
		&sendVoidIDUint, &sendVoidIDUintUint, &sendVoidPtrUintUint, &sendVoidSizeSize, &sendVoidBlitCopy,
		&sendVoidBlitFill, &sendUint, &sendBool, &sendBoolWithInt, &sendUint32, &sendUint16, &sendUint8,
	} {
		purego.RegisterFunc(fn, objcMsgSendPtr)
	}
}

// mtlSize is MTLSize.
type mtlSize struct{ Width, Height, Depth uint64 }

// nsRange is NSRange.
type nsRange struct{ Location, Length uint64 }

// selectors caches sel_registerName, which takes the runtime's global lock.
var selectors sync.Map

func sel(name string) objc.SEL {
	if s, ok := selectors.Load(name); ok {
		return s.(objc.SEL)
	}
	s := objc.RegisterName(name)
	selectors.Store(name, s)
	return s
}

func class(name string) objc.ID { return objc.ID(objc.GetClass(name)) }

// alloc is [[name alloc] init<selector>...] without the init: callers send
// their own initializer.
func alloc(name string) objc.ID { return sendID(class(name), sel("alloc")) }

func newObject(name string) objc.ID { return sendID(class(name), sel("new")) }

func retain(id objc.ID) objc.ID {
	if id == 0 {
		return 0
	}
	return objcRetain(id)
}

func release(id objc.ID) {
	if id != 0 {
		objcRelease(id)
	}
}

// withAutoreleasePool runs fn inside an autorelease pool on one OS thread:
// goroutines have no pool, and a pool must be popped on the thread that
// pushed it.
func withAutoreleasePool(fn func()) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := objcAutoreleasePoolPush()
	defer objcAutoreleasePoolPop(pool)
	fn()
}

// nsString is an autoreleased NSString with s's UTF-8 bytes.
func nsString(s string) objc.ID {
	b := append([]byte(s), 0)
	return objc.Send[objc.ID](class("NSString"), sel("stringWithUTF8String:"),
		unsafe.Pointer(&b[0])) //nolint:gosec // G103: NSString copies the NUL-terminated bytes
}

// goString is an NSString's UTF-8 contents.
func goString(s objc.ID) string {
	if s == 0 {
		return ""
	}
	p := objc.Send[*byte](s, sel("UTF8String"))
	if p == nil {
		return ""
	}
	var n int
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 { //nolint:gosec // G103: UTF8String is NUL-terminated
		n++
	}
	return string(unsafe.Slice(p, n)) //nolint:gosec // G103: copies the n bytes before the NUL
}

// fileURL is an autoreleased file NSURL for path.
func fileURL(path string) objc.ID {
	return sendIDWithID(class("NSURL"), sel("fileURLWithPath:"), nsString(path))
}

// nsArray is an autoreleased NSArray of items.
func nsArray(items ...objc.ID) objc.ID {
	if len(items) == 0 {
		return sendID(class("NSArray"), sel("array"))
	}
	return objc.Send[objc.ID](class("NSArray"), sel("arrayWithObjects:count:"),
		unsafe.Pointer(&items[0]), uint64(len(items))) //nolint:gosec // G103: NSArray retains the items it copies
}

// nsArrayItems is an NSArray's elements, unretained.
func nsArrayItems(array objc.ID) []objc.ID {
	if array == 0 {
		return nil
	}
	n := sendUint(array, sel("count"))
	items := make([]objc.ID, n)
	for i := range items {
		items[i] = sendIDWithUint(array, sel("objectAtIndex:"), uint64(i))
	}
	return items
}

// nsData is an autoreleased NSData copying b.
func nsData(b []byte) objc.ID {
	if len(b) == 0 {
		return sendID(class("NSData"), sel("data"))
	}
	return objc.Send[objc.ID](class("NSData"), sel("dataWithBytes:length:"),
		unsafe.Pointer(&b[0]), uint64(len(b))) //nolint:gosec // G103: NSData copies the bytes
}

// nsErrorText is an NSError's localized description, or "" for nil.
func nsErrorText(err objc.ID) string {
	if err == 0 {
		return ""
	}
	return goString(sendID(err, sel("localizedDescription")))
}

// nsErrorCode is an NSError's code.
func nsErrorCode(err objc.ID) int64 {
	return objc.Send[int64](err, sel("code"))
}

// Grand Central Dispatch: work hops onto a serial queue through one
// trampoline callback, with the Go closure looked up by handle.
var (
	dispatchQueueCreate func(label *byte, attr uintptr) uintptr
	dispatchAsyncF      func(queue uintptr, context uintptr, work uintptr)
	dispatchSyncF       func(queue uintptr, context uintptr, work uintptr)
	dispatchTrampoline  uintptr

	dispatchedWork     sync.Map
	lastDispatchHandle atomic.Uintptr
)

func runDispatchedWork(handle uintptr) {
	work, ok := dispatchedWork.LoadAndDelete(handle)
	if !ok {
		return
	}
	work.(func())()
}

// dispatchQueue is a serial GCD queue.
type dispatchQueue uintptr

func newDispatchQueue(label string) dispatchQueue {
	b := append([]byte(label), 0)
	return dispatchQueue(dispatchQueueCreate(&b[0], 0))
}

// async runs fn on q after what is already queued.
func (q dispatchQueue) async(fn func()) {
	handle := lastDispatchHandle.Add(1)
	dispatchedWork.Store(handle, fn)
	dispatchAsyncF(uintptr(q), handle, dispatchTrampoline)
}

// sync runs fn on q and waits for it. Never call it from q itself.
func (q dispatchQueue) sync(fn func()) {
	handle := lastDispatchHandle.Add(1)
	dispatchedWork.Store(handle, fn)
	dispatchSyncF(uintptr(q), handle, dispatchTrampoline)
}

// errorCompletion is a block for a `void (^)(NSError *)` completion handler
// that runs fn with the error's text ("" on success). The method it is
// passed to copies it, so the caller releases it once that call returns.
func errorCompletion(fn func(errorText string, errorCode int64)) objc.Block {
	return objc.NewBlock(func(_ objc.Block, err objc.ID) {
		code := int64(0)
		if err != 0 {
			code = nsErrorCode(err)
		}
		fn(nsErrorText(err), code)
	})
}
