// mtlv guest implementation: Metal-style objects forwarded to the host over the virtio-gpu
// Metal context (capset 24, protocol v2). THROWAWAY POC.
#include "mtlv.h"
#include "mtlv_proto.h"

#include <cerrno>
#include <chrono>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <condition_variable>
#include <deque>
#include <map>
#include <mutex>
#include <thread>

#include <fcntl.h>
#include <poll.h>
#include <sys/ioctl.h>
#include <sys/mman.h>
#include <unistd.h>

#include <drm/drm.h>
#include <drm/virtgpu_drm.h>

namespace mtlv {

static const size_t kHostPage = 16384;

static size_t round_up(size_t v, size_t a) { return (v + a - 1) / a * a; }

static void die(const char * what) {
    fprintf(stderr, "mtlv: fatal: %s (errno=%d %s)\n", what, errno, strerror(errno));
    abort();
}

void Object::retain() { rc_.fetch_add(1, std::memory_order_relaxed); }
void Object::release() {
    if (rc_.fetch_sub(1, std::memory_order_acq_rel) == 1) delete this;
}

// ---------------------------------------------------------------------------------------------
// record builder

struct Rec {
    std::vector<uint8_t> & out;
    size_t at;
    Rec(std::vector<uint8_t> & o, uint32_t op) : out(o), at(o.size()) { u32(op); u32(0); }
    ~Rec() {
        pad();
        uint32_t len = (uint32_t)(out.size() - at);
        memcpy(&out[at + 4], &len, 4);
    }
    void u32(uint32_t v) { bytes(&v, 4); }
    void u64(uint64_t v) { bytes(&v, 8); }
    void bytes(const void * p, size_t n) {
        const uint8_t * b = (const uint8_t *)p;
        out.insert(out.end(), b, b + n);
    }
    void pad() { while (out.size() % 4) out.push_back(0); }
    void str(const char * s, size_t n) { u32((uint32_t)n); bytes(s, n); pad(); }
    void str(const std::string & s) { str(s.data(), s.size()); }
};

// ---------------------------------------------------------------------------------------------
// device

class DeviceImpl;
class CommandBufferImpl;

struct Blob {
    uint32_t bo = 0, res = 0;
    void * map = nullptr;
    size_t size = 0;
};

class DeviceImpl final : public Device {
public:
    int fd = -1;
    mtlv_caps caps{};
    Blob reply, status;
    std::atomic<uint32_t> next_id{1};
    std::atomic<uint64_t> next_blob_id{1};
    std::atomic<uint64_t> allocated{0};

    std::mutex query_mu;
    uint32_t query_seq = 0;

    // submission order (enqueue order) for ring 0
    std::mutex submit_mu;
    uint64_t next_enqueue = 0;
    uint64_t next_submit = 0;
    std::map<uint64_t, CommandBufferImpl *> ready;

    // pool of mapped blobs for small shared buffers (staging for private-buffer uploads/downloads,
    // per-token input/output copies). Creating a mapped blob costs several driver round trips.
    std::mutex pool_mu;
    std::multimap<size_t, Blob> pool;
    size_t pool_bytes = 0;
    static constexpr size_t kPoolItemMax = 64u << 20;
    static constexpr size_t kPoolMax = 256u << 20;

    // completion thread
    std::mutex comp_mu;
    std::condition_variable comp_cv;
    std::deque<CommandBufferImpl *> inflight;
    std::thread completer;

    bool init();
    int blob_create(size_t size, bool mapped, Blob * b);
    void blob_free(Blob * b);
    int execbuf(const std::vector<uint8_t> & cmd, uint32_t ring); // returns fence fd
    static void wait_fence(int fence_fd);
    // Runs one ring-1 query. Fills out (reply data) and returns err.
    int32_t query(std::vector<uint8_t> & payload, std::vector<uint8_t> * out);
    void flush_ready_locked();
    void completion_loop();
};

static DeviceImpl * g_device = nullptr;
static std::mutex g_device_mu;

static int64_t getparam(int fd, uint64_t p) {
    int v = 0;
    drm_virtgpu_getparam gp{};
    gp.param = p;
    gp.value = (uintptr_t)&v;
    if (ioctl(fd, DRM_IOCTL_VIRTGPU_GETPARAM, &gp)) return -errno;
    return v;
}

bool DeviceImpl::init() {
    const char * node = getenv("MTLV_RENDER_NODE");
    fd = open(node ? node : "/dev/dri/renderD128", O_RDWR | O_CLOEXEC);
    if (fd < 0) return false;
    if (getparam(fd, VIRTGPU_PARAM_CONTEXT_INIT) != 1 || getparam(fd, VIRTGPU_PARAM_RESOURCE_BLOB) != 1) {
        close(fd);
        fd = -1;
        return false;
    }
    drm_virtgpu_get_caps gc{};
    gc.cap_set_id = MTLV_CAPSET_ID;
    gc.cap_set_ver = MTLV_CAPSET_VERSION;
    gc.addr = (uintptr_t)&caps;
    gc.size = sizeof caps;
    if (ioctl(fd, DRM_IOCTL_VIRTGPU_GET_CAPS, &gc) || caps.magic != MTLV_MAGIC || caps.version != MTLV_CAPSET_VERSION) {
        close(fd);
        fd = -1;
        return false;
    }
    drm_virtgpu_context_set_param params[] = {
        {VIRTGPU_CONTEXT_PARAM_CAPSET_ID, MTLV_CAPSET_ID},
        {VIRTGPU_CONTEXT_PARAM_NUM_RINGS, 2},
    };
    drm_virtgpu_context_init ci{};
    ci.num_params = 2;
    ci.ctx_set_params = (uintptr_t)params;
    if (ioctl(fd, DRM_IOCTL_VIRTGPU_CONTEXT_INIT, &ci)) die("CONTEXT_INIT");

    if (blob_create(MTLV_REPLY_SIZE, true, &reply)) die("reply blob");
    if (blob_create(MTLV_STATUS_SLOTS * MTLV_STATUS_SLOT_SIZE, true, &status)) die("status blob");

    completer = std::thread([this] { completion_loop(); });
    completer.detach();

    std::vector<uint8_t> p;
    { Rec r(p, MTLV_OP_SETUP); r.u32(0); r.u32(reply.res); r.u32(status.res); }
    if (query(p, nullptr) != 0) die("SETUP");
    return true;
}

int DeviceImpl::blob_create(size_t size, bool mapped, Blob * b) {
    *b = Blob{};
    b->size = round_up(size ? size : 1, kHostPage);
    drm_virtgpu_resource_create_blob rc{};
    rc.blob_mem = VIRTGPU_BLOB_MEM_HOST3D;
    rc.blob_flags = mapped ? VIRTGPU_BLOB_FLAG_USE_MAPPABLE : VIRTGPU_BLOB_FLAG_USE_SHAREABLE;
    rc.size = b->size;
    rc.blob_id = next_blob_id.fetch_add(1);
    if (ioctl(fd, DRM_IOCTL_VIRTGPU_RESOURCE_CREATE_BLOB, &rc)) return -errno;
    b->bo = rc.bo_handle;
    b->res = rc.res_handle;
    if (mapped) {
        drm_virtgpu_map m{};
        m.handle = b->bo;
        if (ioctl(fd, DRM_IOCTL_VIRTGPU_MAP, &m)) {
            int e = errno;
            blob_free(b);
            return -e;
        }
        void * p = mmap(nullptr, b->size, PROT_READ | PROT_WRITE, MAP_SHARED, fd, (off_t)m.offset);
        if (p == MAP_FAILED) {
            int e = errno;
            blob_free(b);
            return -e;
        }
        b->map = p;
    }
    allocated.fetch_add(b->size);
    return 0;
}

void DeviceImpl::blob_free(Blob * b) {
    if (b->map) munmap(b->map, b->size);
    if (b->bo) {
        drm_gem_close gc{};
        gc.handle = b->bo;
        ioctl(fd, DRM_IOCTL_GEM_CLOSE, &gc);
        allocated.fetch_sub(b->size);
    }
    *b = Blob{};
}

int DeviceImpl::execbuf(const std::vector<uint8_t> & cmd, uint32_t ring) {
    drm_virtgpu_execbuffer eb{};
    eb.flags = VIRTGPU_EXECBUF_FENCE_FD_OUT | VIRTGPU_EXECBUF_RING_IDX;
    eb.size = (uint32_t)cmd.size();
    eb.command = (uintptr_t)cmd.data();
    eb.fence_fd = -1;
    eb.ring_idx = ring;
    while (ioctl(fd, DRM_IOCTL_VIRTGPU_EXECBUFFER, &eb)) {
        if (errno != EINTR && errno != EAGAIN) die("EXECBUFFER");
    }
    return eb.fence_fd;
}

void DeviceImpl::wait_fence(int fence_fd) {
    pollfd p{fence_fd, POLLIN, 0};
    while (poll(&p, 1, -1) < 0) {
        if (errno != EINTR) die("poll fence");
    }
    close(fence_fd);
}

int32_t DeviceImpl::query(std::vector<uint8_t> & payload, std::vector<uint8_t> * out) {
    std::lock_guard<std::mutex> lk(query_mu);
    uint32_t seq = ++query_seq;
    memcpy(&payload[8], &seq, 4); // first body word of every query record is its seq
    int f = execbuf(payload, MTLV_RING_QUERY);
    wait_fence(f);
    const mtlv_reply * h = (const mtlv_reply *)reply.map;
    if (h->seq != seq) {
        fprintf(stderr, "mtlv: reply seq mismatch (%u != %u)\n", h->seq, seq);
        return -1;
    }
    uint32_t len = h->len < MTLV_REPLY_SIZE - sizeof(mtlv_reply) ? h->len : 0;
    if (out) {
        const uint8_t * d = (const uint8_t *)reply.map + sizeof(mtlv_reply);
        out->assign(d, d + len);
    }
    return h->err;
}

// ---------------------------------------------------------------------------------------------
// objects

class BufferImpl final : public Buffer {
public:
    DeviceImpl * dev;
    Blob blob;
    bool shared;
    bool pooled = false;
    size_t requested;
    ~BufferImpl() override {
        if (pooled) {
            std::lock_guard<std::mutex> lk(dev->pool_mu);
            if (dev->pool_bytes + blob.size <= DeviceImpl::kPoolMax) {
                dev->pool.emplace(blob.size, blob);
                dev->pool_bytes += blob.size;
                return;
            }
        }
        dev->blob_free(&blob);
    }
};

static size_t pool_bucket(size_t n) {
    size_t b = kHostPage;
    while (b < n) b <<= 1;
    return b;
}

void * Buffer::contents() const { return static_cast<const BufferImpl *>(this)->blob.map; }
size_t Buffer::length() const { return static_cast<const BufferImpl *>(this)->requested; }
bool Buffer::isShared() const { return static_cast<const BufferImpl *>(this)->shared; }
uint32_t Buffer::resourceID() const { return static_cast<const BufferImpl *>(this)->blob.res; }

FunctionConstantValues * FunctionConstantValues::create() { return new FunctionConstantValues(); }

void FunctionConstantValues::setConstantValue(const void * value, DataType type, int index) {
    uint32_t v = 0;
    switch (type) {
        case DataTypeShort: { int16_t x; memcpy(&x, value, 2); v = (uint32_t)(int32_t)x; } break;
        case DataTypeInt:   { int32_t x; memcpy(&x, value, 4); v = (uint32_t)x; } break;
        case DataTypeBool:  { bool x;    memcpy(&x, value, 1); v = x ? 1u : 0u; } break;
    }
    for (auto & e : entries_) {
        if (e.index == index) { e.type = type; e.value = v; return; }
    }
    entries_.push_back({index, type, v});
}

static void free_object(DeviceImpl * dev, uint32_t type, uint32_t id) {
    std::vector<uint8_t> p;
    { Rec r(p, MTLV_OP_OBJECT_FREE); r.u32(0); r.u32(type); r.u32(id); }
    dev->query(p, nullptr);
}

class LibraryImpl final : public Library {
public:
    DeviceImpl * dev;
    uint32_t id;
    ~LibraryImpl() override { free_object(dev, MTLV_OBJ_LIBRARY, id); }
};

class FunctionImpl final : public Function {
public:
    LibraryImpl * lib;
    std::string fname;
    std::vector<FunctionConstantValues::Entry> consts;
    ~FunctionImpl() override { lib->release(); }
};

const std::string & Function::name() const { return static_cast<const FunctionImpl *>(this)->fname; }

Function * Library::newFunctionWithName(const char * name) { return newFunctionWithName(name, nullptr, nullptr); }

Function * Library::newFunctionWithName(const char * name, FunctionConstantValues * cv, std::string * error) {
    (void)error; // resolved (and reported) when the pipeline is created on the host
    auto * f = new FunctionImpl();
    f->lib = static_cast<LibraryImpl *>(this);
    f->lib->retain();
    f->fname = name;
    if (cv) f->consts = cv->entries();
    return f;
}

std::vector<std::string> Library::functionNames() {
    auto * self = static_cast<LibraryImpl *>(this);
    std::vector<uint8_t> p, out;
    { Rec r(p, MTLV_OP_LIBRARY_NAMES); r.u32(0); r.u32(self->id); }
    std::vector<std::string> names;
    if (self->dev->query(p, &out) != 0) return names;
    size_t i = 0;
    while (i < out.size()) {
        size_t j = i;
        while (j < out.size() && out[j]) j++;
        if (j > i) names.emplace_back((const char *)&out[i], j - i);
        i = j + 1;
    }
    return names;
}

class PipelineImpl final : public ComputePipelineState {
public:
    DeviceImpl * dev;
    uint32_t id;
    mtlv_pipeline_info info{};
    ~PipelineImpl() override { free_object(dev, MTLV_OBJ_PIPELINE, id); }
};

uint32_t ComputePipelineState::maxTotalThreadsPerThreadgroup() const {
    return static_cast<const PipelineImpl *>(this)->info.max_total_threads_per_threadgroup;
}
uint32_t ComputePipelineState::threadExecutionWidth() const {
    return static_cast<const PipelineImpl *>(this)->info.thread_execution_width;
}
uint32_t ComputePipelineState::staticThreadgroupMemoryLength() const {
    return static_cast<const PipelineImpl *>(this)->info.static_threadgroup_memory_length;
}

class EventImpl final : public SharedEvent {
public:
    DeviceImpl * dev;
    uint32_t id;
    ~EventImpl() override { free_object(dev, MTLV_OBJ_EVENT, id); }
};

uint64_t SharedEvent::signaledValue() {
    auto * self = static_cast<EventImpl *>(this);
    std::vector<uint8_t> p, out;
    { Rec r(p, MTLV_OP_EVENT_QUERY); r.u32(0); r.u32(self->id); }
    if (self->dev->query(p, &out) != 0 || out.size() < 8) return 0;
    uint64_t v;
    memcpy(&v, out.data(), 8);
    return v;
}

bool SharedEvent::waitUntilSignaledValue(uint64_t value, uint64_t timeout_ms) {
    auto start = std::chrono::steady_clock::now();
    for (;;) {
        if (signaledValue() >= value) return true;
        if (std::chrono::steady_clock::now() - start > std::chrono::milliseconds(timeout_ms)) return false;
        std::this_thread::sleep_for(std::chrono::microseconds(50));
    }
}

// ---------------------------------------------------------------------------------------------
// command buffers

class CommandBufferImpl final : public CommandBuffer {
public:
    DeviceImpl * dev;
    std::vector<uint8_t> stream;
    uint64_t seq = UINT64_MAX;
    std::atomic<int> st{CommandBufferStatusNotEnqueued};
    std::string err;
    int fence_fd = -1;
    std::vector<std::function<void(CommandBuffer *)>> handlers;
    std::mutex mu;
    std::condition_variable cv;
    bool done = false;

    explicit CommandBufferImpl(DeviceImpl * d) : dev(d) {
        Rec r(stream, MTLV_OP_CB_BEGIN);
        r.u32(0); // cb seq, patched at submit
        r.u32(0); // status slot
    }
};

class ComputeEncoderImpl final : public ComputeCommandEncoder {
public:
    CommandBufferImpl * cb;
    ~ComputeEncoderImpl() override { cb->release(); }
};

class BlitEncoderImpl final : public BlitCommandEncoder {
public:
    CommandBufferImpl * cb;
    ~BlitEncoderImpl() override { cb->release(); }
};

ComputeCommandEncoder * CommandBuffer::computeCommandEncoder() { return computeCommandEncoder(false); }

ComputeCommandEncoder * CommandBuffer::computeCommandEncoder(bool concurrent) {
    auto * self = static_cast<CommandBufferImpl *>(this);
    { Rec r(self->stream, MTLV_OP_ENC_COMPUTE); r.u32(concurrent ? 1 : 0); }
    auto * e = new ComputeEncoderImpl();
    e->cb = self;
    self->retain();
    return e;
}

BlitCommandEncoder * CommandBuffer::blitCommandEncoder() {
    auto * self = static_cast<CommandBufferImpl *>(this);
    { Rec r(self->stream, MTLV_OP_ENC_BLIT); }
    auto * e = new BlitEncoderImpl();
    e->cb = self;
    self->retain();
    return e;
}

void CommandBuffer::encodeSignalEvent(SharedEvent * ev, uint64_t value) {
    auto * self = static_cast<CommandBufferImpl *>(this);
    Rec r(self->stream, MTLV_OP_EVENT_SIGNAL);
    r.u32(static_cast<EventImpl *>(ev)->id);
    r.u32(0);
    r.u64(value);
}

void CommandBuffer::encodeWaitForEvent(SharedEvent * ev, uint64_t value) {
    auto * self = static_cast<CommandBufferImpl *>(this);
    Rec r(self->stream, MTLV_OP_EVENT_WAIT);
    r.u32(static_cast<EventImpl *>(ev)->id);
    r.u32(0);
    r.u64(value);
}

void CommandBuffer::addCompletedHandler(std::function<void(CommandBuffer *)> handler) {
    auto * self = static_cast<CommandBufferImpl *>(this);
    std::lock_guard<std::mutex> lk(self->mu);
    self->handlers.push_back(std::move(handler));
}

void CommandBuffer::enqueue() {
    auto * self = static_cast<CommandBufferImpl *>(this);
    std::lock_guard<std::mutex> lk(self->dev->submit_mu);
    if (self->seq == UINT64_MAX) {
        self->seq = self->dev->next_enqueue++;
        self->st = CommandBufferStatusEnqueued;
    }
}

void CommandBuffer::commit() {
    auto * self = static_cast<CommandBufferImpl *>(this);
    enqueue();
    DeviceImpl * dev = self->dev;
    std::lock_guard<std::mutex> lk(dev->submit_mu);
    self->st = CommandBufferStatusCommitted;
    self->retain(); // held until completion
    dev->ready[self->seq] = self;
    dev->flush_ready_locked();
}

void DeviceImpl::flush_ready_locked() {
    for (;;) {
        auto it = ready.find(next_submit);
        if (it == ready.end()) return;
        CommandBufferImpl * cb = it->second;
        ready.erase(it);
        next_submit++;
        uint32_t seq32 = (uint32_t)cb->seq;
        uint32_t slot = seq32 % MTLV_STATUS_SLOTS;
        memcpy(&cb->stream[8], &seq32, 4);
        memcpy(&cb->stream[12], &slot, 4);
        cb->fence_fd = execbuf(cb->stream, MTLV_RING_CMD);
        cb->st = CommandBufferStatusScheduled;
        {
            std::lock_guard<std::mutex> lk(comp_mu);
            inflight.push_back(cb);
        }
        comp_cv.notify_one();
    }
}

void DeviceImpl::completion_loop() {
    for (;;) {
        CommandBufferImpl * cb;
        {
            std::unique_lock<std::mutex> lk(comp_mu);
            comp_cv.wait(lk, [this] { return !inflight.empty(); });
            cb = inflight.front();
            inflight.pop_front();
        }
        wait_fence(cb->fence_fd);
        cb->fence_fd = -1;
        uint32_t slot = (uint32_t)cb->seq % MTLV_STATUS_SLOTS;
        const mtlv_status * s = (const mtlv_status *)((uint8_t *)status.map + slot * MTLV_STATUS_SLOT_SIZE);
        std::vector<std::function<void(CommandBuffer *)>> hs;
        {
            std::lock_guard<std::mutex> lk(cb->mu);
            if (s->seq != (uint32_t)cb->seq) {
                cb->err = "status slot mismatch";
                cb->st = CommandBufferStatusError;
            } else if (s->err) {
                cb->err.assign(s->msg, strnlen(s->msg, sizeof s->msg));
                cb->st = CommandBufferStatusError;
            } else {
                cb->st = CommandBufferStatusCompleted;
            }
            cb->done = true;
            hs.swap(cb->handlers);
        }
        cb->cv.notify_all();
        for (auto & h : hs) h(cb);
        cb->release();
    }
}

void CommandBuffer::waitUntilCompleted() {
    auto * self = static_cast<CommandBufferImpl *>(this);
    std::unique_lock<std::mutex> lk(self->mu);
    self->cv.wait(lk, [self] { return self->done; });
}

CommandBufferStatus CommandBuffer::status() {
    return (CommandBufferStatus) static_cast<CommandBufferImpl *>(this)->st.load();
}

const char * CommandBuffer::errorMessage() {
    auto * self = static_cast<CommandBufferImpl *>(this);
    return self->st.load() == CommandBufferStatusError ? self->err.c_str() : nullptr;
}

// ---------------------------------------------------------------------------------------------
// encoders

static CommandBufferImpl * cb_of(ComputeCommandEncoder * e) { return static_cast<ComputeEncoderImpl *>(e)->cb; }
static CommandBufferImpl * cb_of(BlitCommandEncoder * e) { return static_cast<BlitEncoderImpl *>(e)->cb; }

void ComputeCommandEncoder::setComputePipelineState(ComputePipelineState * p) {
    Rec r(cb_of(this)->stream, MTLV_OP_SET_PIPELINE);
    r.u32(static_cast<PipelineImpl *>(p)->id);
}

void ComputeCommandEncoder::setBuffer(Buffer * b, size_t offset, int index) {
    Rec r(cb_of(this)->stream, MTLV_OP_SET_BUFFER);
    r.u32((uint32_t)index);
    r.u32(b ? b->resourceID() : 0);
    r.u64(offset);
}

void ComputeCommandEncoder::setBytes(const void * bytes, size_t length, int index) {
    Rec r(cb_of(this)->stream, MTLV_OP_SET_BYTES);
    r.u32((uint32_t)index);
    r.u32((uint32_t)length);
    r.bytes(bytes, length);
}

void ComputeCommandEncoder::setThreadgroupMemoryLength(size_t length, int index) {
    Rec r(cb_of(this)->stream, MTLV_OP_SET_TG_MEM);
    r.u32((uint32_t)index);
    r.u32((uint32_t)length);
}

void ComputeCommandEncoder::dispatchThreadgroups(Size tg, Size tptg) {
    Rec r(cb_of(this)->stream, MTLV_OP_DISPATCH);
    r.u32((uint32_t)tg.width); r.u32((uint32_t)tg.height); r.u32((uint32_t)tg.depth);
    r.u32((uint32_t)tptg.width); r.u32((uint32_t)tptg.height); r.u32((uint32_t)tptg.depth);
}

void ComputeCommandEncoder::memoryBarrierWithScopeBuffers() { Rec r(cb_of(this)->stream, MTLV_OP_BARRIER); }
void ComputeCommandEncoder::pushDebugGroup(const char *) {}
void ComputeCommandEncoder::popDebugGroup() {}
void ComputeCommandEncoder::endEncoding() { Rec r(cb_of(this)->stream, MTLV_OP_ENC_END); }

void BlitCommandEncoder::copyFromBuffer(Buffer * src, size_t srcOffset, Buffer * dst, size_t dstOffset, size_t size) {
    Rec r(cb_of(this)->stream, MTLV_OP_BLIT_COPY);
    r.u32(src->resourceID());
    r.u32(dst->resourceID());
    r.u64(srcOffset);
    r.u64(dstOffset);
    r.u64(size);
}

void BlitCommandEncoder::fillBuffer(Buffer * b, size_t offset, size_t length, uint8_t value) {
    Rec r(cb_of(this)->stream, MTLV_OP_BLIT_FILL);
    r.u32(b->resourceID());
    r.u32(value);
    r.u64(offset);
    r.u64(length);
}

void BlitCommandEncoder::endEncoding() { Rec r(cb_of(this)->stream, MTLV_OP_ENC_END); }

// ---------------------------------------------------------------------------------------------
// queue + device API

class QueueImpl final : public CommandQueue {
public:
    DeviceImpl * dev;
};

CommandBuffer * CommandQueue::commandBuffer() {
    return new CommandBufferImpl(static_cast<QueueImpl *>(this)->dev);
}
CommandBuffer * CommandQueue::commandBufferWithUnretainedReferences() { return commandBuffer(); }

Device * Device::createSystemDefault() {
    std::lock_guard<std::mutex> lk(g_device_mu);
    if (!g_device) {
        auto * d = new DeviceImpl();
        if (!d->init()) {
            delete d;
            return nullptr;
        }
        g_device = d;
    }
    g_device->retain();
    return g_device;
}

static const DeviceImpl * D(const Device * d) { return static_cast<const DeviceImpl *>(d); }

const char * Device::name() const { return D(this)->caps.name; }
bool Device::supportsFamily(int family) const {
    const auto & c = D(this)->caps;
    for (uint32_t i = 0; i < c.n_families && i < MTLV_MAX_FAMILIES; i++)
        if (c.families[i] == family) return true;
    return false;
}
bool Device::hasUnifiedMemory() const { return D(this)->caps.has_unified_memory != 0; }
DeviceLocation Device::location() const { return (DeviceLocation)D(this)->caps.location; }
uint64_t Device::maxBufferLength() const { return D(this)->caps.max_buffer_length; }
uint64_t Device::recommendedMaxWorkingSetSize() const { return D(this)->caps.recommended_max_working_set_size; }
uint64_t Device::maxThreadgroupMemoryLength() const { return D(this)->caps.max_threadgroup_memory_length; }
uint64_t Device::currentAllocatedSize() const { return D(this)->allocated.load(); }

CommandQueue * Device::newCommandQueue() {
    auto * q = new QueueImpl();
    q->dev = static_cast<DeviceImpl *>(this);
    return q;
}

Buffer * Device::newBuffer(size_t length, bool shared) {
    auto * dev = static_cast<DeviceImpl *>(this);
    auto * b = new BufferImpl();
    b->dev = dev;
    b->shared = shared;
    b->requested = length;
    if (shared && length <= DeviceImpl::kPoolItemMax) {
        size_t sz = pool_bucket(length);
        b->pooled = true;
        std::lock_guard<std::mutex> lk(dev->pool_mu);
        auto it = dev->pool.find(sz);
        if (it != dev->pool.end()) {
            b->blob = it->second;
            dev->pool.erase(it);
            dev->pool_bytes -= sz;
            return b;
        }
        length = sz;
    }
    int r = dev->blob_create(length, shared, &b->blob);
    if (r) {
        fprintf(stderr, "mtlv: %s buffer of %zu bytes failed: %s\n", shared ? "shared" : "private", length, strerror(-r));
        b->blob = Blob{};
        delete b;
        return nullptr;
    }
    return b;
}

Library * Device::newLibraryWithSource(const char * source, size_t length, const CompileOptions & options, std::string * error) {
    auto * dev = static_cast<DeviceImpl *>(this);
    uint32_t id = dev->next_id.fetch_add(1);
    std::vector<uint8_t> p, out;
    {
        Rec r(p, MTLV_OP_LIBRARY_NEW);
        r.u32(0);
        r.u32(id);
        r.u32(options.languageVersion);
        r.u32((uint32_t)options.preprocessorMacros.size());
        for (auto & kv : options.preprocessorMacros) { r.str(kv.first); r.str(kv.second); }
        r.str(source, length);
    }
    if (dev->query(p, &out) != 0) {
        if (error) error->assign(out.begin(), out.end());
        return nullptr;
    }
    auto * l = new LibraryImpl();
    l->dev = dev;
    l->id = id;
    return l;
}

ComputePipelineState * Device::newComputePipelineStateWithFunction(Function * fn, std::string * error) {
    auto * dev = static_cast<DeviceImpl *>(this);
    auto * f = static_cast<FunctionImpl *>(fn);
    uint32_t id = dev->next_id.fetch_add(1);
    std::vector<uint8_t> p, out;
    {
        Rec r(p, MTLV_OP_PIPELINE_NEW);
        r.u32(0);
        r.u32(id);
        r.u32(f->lib->id);
        r.u32((uint32_t)f->consts.size());
        r.str(f->fname);
        for (auto & c : f->consts) {
            r.u32((uint32_t)c.index);
            r.u32(c.type == DataTypeShort ? MTLV_CONST_SHORT : c.type == DataTypeInt ? MTLV_CONST_INT : MTLV_CONST_BOOL);
            r.u32(c.value);
        }
    }
    if (dev->query(p, &out) != 0 || out.size() < sizeof(mtlv_pipeline_info)) {
        if (error) error->assign(out.begin(), out.end());
        return nullptr;
    }
    auto * ps = new PipelineImpl();
    ps->dev = dev;
    ps->id = id;
    memcpy(&ps->info, out.data(), sizeof ps->info);
    return ps;
}

SharedEvent * Device::newSharedEvent() {
    auto * dev = static_cast<DeviceImpl *>(this);
    uint32_t id = dev->next_id.fetch_add(1);
    std::vector<uint8_t> p;
    { Rec r(p, MTLV_OP_EVENT_NEW); r.u32(0); r.u32(id); }
    if (dev->query(p, nullptr) != 0) return nullptr;
    auto * e = new EventImpl();
    e->dev = dev;
    e->id = id;
    return e;
}

} // namespace mtlv
