// mtlv: a tiny C++ stand-in for the slice of Metal that llama.cpp's Metal backend uses,
// implemented on Linux by forwarding to the host GPU over the virtio-gpu Metal context.
// THROWAWAY POC. Semantics follow Metal; reference counting follows ObjC manual retain/release:
// every new*/factory function returns a +1 reference; call release() when done.
#pragma once

#include <atomic>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <string>
#include <utility>
#include <vector>

namespace mtlv {

class Object {
public:
    void retain();
    void release();
protected:
    Object() = default;
    virtual ~Object() = default;
private:
    std::atomic<int> rc_{1};
};

// MTLGPUFamily values used by ggml-metal.
enum GPUFamily : int {
    GPUFamilyApple7  = 1007, GPUFamilyApple8  = 1008, GPUFamilyApple9  = 1009, GPUFamilyApple10 = 1010,
    GPUFamilyMac2    = 2002,
    GPUFamilyCommon3 = 3003,
    GPUFamilyMetal3  = 5001, GPUFamilyMetal4  = 5002,
};

enum DataType { DataTypeShort, DataTypeInt, DataTypeBool };

enum CommandBufferStatus {
    CommandBufferStatusNotEnqueued = 0,
    CommandBufferStatusEnqueued    = 1,
    CommandBufferStatusCommitted   = 2,
    CommandBufferStatusScheduled   = 3,
    CommandBufferStatusCompleted   = 4,
    CommandBufferStatusError       = 5,
};

enum DeviceLocation { DeviceLocationBuiltIn = 0, DeviceLocationSlot = 1, DeviceLocationExternal = 2 };

struct Size { size_t width, height, depth; };

class Device;
class Buffer;
class Library;
class Function;
class ComputePipelineState;
class CommandQueue;
class CommandBuffer;
class ComputeCommandEncoder;
class BlitCommandEncoder;
class SharedEvent;
class FunctionConstantValues;

struct CompileOptions {
    std::vector<std::pair<std::string, std::string>> preprocessorMacros;
    uint32_t languageVersion = 0; // 0 = default; (4 << 16) = Metal 4.0
};

class FunctionConstantValues : public Object {
public:
    static FunctionConstantValues * create();
    void setConstantValue(const void * value, DataType type, int index);
    struct Entry { int index; DataType type; uint32_t value; };
    const std::vector<Entry> & entries() const { return entries_; }
private:
    std::vector<Entry> entries_;
};

class Buffer : public Object {
public:
    // CPU pointer for shared (guest-mapped) buffers; nullptr for private (GPU-only) buffers.
    void * contents() const;
    size_t length() const;
    bool   isShared() const;
    uint32_t resourceID() const; // host-visible id (virtio-gpu resource)
};

class Function : public Object {
public:
    const std::string & name() const;
};

class Library : public Object {
public:
    // Function objects are resolved on the host when a pipeline is created.
    Function * newFunctionWithName(const char * name);
    Function * newFunctionWithName(const char * name, FunctionConstantValues * cv, std::string * error);
    std::vector<std::string> functionNames(); // synchronous query
};

class ComputePipelineState : public Object {
public:
    uint32_t maxTotalThreadsPerThreadgroup() const;
    uint32_t threadExecutionWidth() const;
    uint32_t staticThreadgroupMemoryLength() const;
};

class SharedEvent : public Object {
public:
    uint64_t signaledValue();                                   // synchronous query
    bool waitUntilSignaledValue(uint64_t value, uint64_t timeout_ms);
};

class ComputeCommandEncoder : public Object {
public:
    void setComputePipelineState(ComputePipelineState * p);
    void setBuffer(Buffer * b, size_t offset, int index);
    void setBytes(const void * bytes, size_t length, int index);
    void setThreadgroupMemoryLength(size_t length, int index);
    void dispatchThreadgroups(Size threadgroups, Size threadsPerThreadgroup);
    void memoryBarrierWithScopeBuffers();
    void pushDebugGroup(const char * name);
    void popDebugGroup();
    void endEncoding();
};

class BlitCommandEncoder : public Object {
public:
    void copyFromBuffer(Buffer * src, size_t srcOffset, Buffer * dst, size_t dstOffset, size_t size);
    void fillBuffer(Buffer * b, size_t offset, size_t length, uint8_t value);
    void endEncoding();
};

class CommandBuffer : public Object {
public:
    ComputeCommandEncoder * computeCommandEncoder();                   // serial dispatch
    ComputeCommandEncoder * computeCommandEncoder(bool concurrent);
    BlitCommandEncoder    * blitCommandEncoder();
    void encodeSignalEvent(SharedEvent * e, uint64_t value);
    void encodeWaitForEvent(SharedEvent * e, uint64_t value);
    void addCompletedHandler(std::function<void(CommandBuffer *)> handler);
    void enqueue();                 // reserves this buffer's position in its queue
    void commit();                  // submits once all earlier-enqueued buffers are committed
    void waitUntilCompleted();
    CommandBufferStatus status();
    const char * errorMessage();    // nullptr unless status() == Error
};

class CommandQueue : public Object {
public:
    CommandBuffer * commandBuffer();
    CommandBuffer * commandBufferWithUnretainedReferences();
};

class Device : public Object {
public:
    // Opens /dev/dri/renderD128 and initialises the Metal context. Returns nullptr if unavailable.
    static Device * createSystemDefault();

    const char * name() const;
    bool supportsFamily(int family) const;
    bool hasUnifiedMemory() const;
    DeviceLocation location() const;
    uint64_t maxBufferLength() const;
    uint64_t recommendedMaxWorkingSetSize() const;
    uint64_t maxThreadgroupMemoryLength() const;
    uint64_t currentAllocatedSize() const; // guest-tracked blob bytes

    CommandQueue * newCommandQueue();
    // shared=true: host memory mapped into this process (contents() valid);
    // shared=false: GPU-only, fill via blit copies from a shared buffer.
    Buffer * newBuffer(size_t length, bool shared);
    Library * newLibraryWithSource(const char * source, size_t length, const CompileOptions & options, std::string * error);
    ComputePipelineState * newComputePipelineStateWithFunction(Function * f, std::string * error);
    SharedEvent * newSharedEvent();
};

} // namespace mtlv
