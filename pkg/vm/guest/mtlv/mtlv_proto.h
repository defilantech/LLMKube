/* POC wire protocol v2 for the Metal virtio-gpu context type (capset 24).
 * THROWAWAY: not a design. Mirrored by host/Sources/mvgpu-host/Protocol.swift.
 *
 * Transport: virtio-gpu SUBMIT_3D payload = sequence of records {u32 op, u32 len_incl_header},
 * little-endian, every record padded to 4 bytes. Two rings per context:
 *   ring 0: command buffers. First record CB_BEGIN; host completes (fence) after GPU completion
 *           and writes the status slot. Completions are returned in submission order.
 *   ring 1: synchronous queries, exactly one query op per submit. Host writes the reply blob
 *           before the fence signals.
 */
#ifndef MTLV_PROTO_H
#define MTLV_PROTO_H
#include <stdint.h>

#define MTLV_CAPSET_ID      24u
#define MTLV_CAPSET_VERSION 2u
#define MTLV_MAGIC          0x4D544C56u /* 'MTLV' */

#define MTLV_RING_CMD   0u
#define MTLV_RING_QUERY 1u

#define MTLV_MAX_FAMILIES     32
#define MTLV_STATUS_SLOTS     4096u
#define MTLV_STATUS_SLOT_SIZE 64u
#define MTLV_REPLY_SIZE       (4u << 20)

struct mtlv_caps {
    uint32_t magic;
    uint32_t version;
    uint64_t shm_size;
    uint32_t host_page_size;
    uint32_t max_buffer_bindings;
    char     name[128];
    uint64_t max_buffer_length;
    uint64_t recommended_max_working_set_size;
    uint64_t max_threadgroup_memory_length;
    uint32_t has_unified_memory;
    uint32_t location;          /* MTLDeviceLocation */
    uint32_t n_families;
    int32_t  families[MTLV_MAX_FAMILIES]; /* MTLGPUFamily values the device supports */
};

/* ring 1 reply blob header; data follows */
struct mtlv_reply {
    uint32_t seq;   /* echoes the query seq */
    int32_t  err;   /* 0 ok; nonzero: data holds a NUL-terminated message */
    uint32_t len;   /* bytes of data */
    uint32_t pad;
};

/* ring 0 status slot (slot = seq % MTLV_STATUS_SLOTS) */
struct mtlv_status {
    uint32_t seq;
    int32_t  err;   /* 0 completed; nonzero error */
    char     msg[56];
};

enum mtlv_op {
    /* ring 1 (queries); each starts with u32 query_seq */
    MTLV_OP_SETUP            = 1,  /* seq, reply_res, status_res */
    MTLV_OP_LIBRARY_NEW      = 2,  /* seq, lib_id, lang_version, n_macros, {klen,k,vlen,v}*, src_len, src */
    MTLV_OP_LIBRARY_NAMES    = 3,  /* seq, lib_id -> NUL-separated names */
    MTLV_OP_PIPELINE_NEW     = 4,  /* seq, pipe_id, lib_id, n_consts, name_len, name, {idx,type,value}* -> mtlv_pipeline_info */
    MTLV_OP_EVENT_NEW        = 5,  /* seq, event_id */
    MTLV_OP_EVENT_QUERY      = 6,  /* seq, event_id -> u64 signaled value */
    MTLV_OP_OBJECT_FREE      = 7,  /* seq, type, id */
    MTLV_OP_MEMORY_INFO      = 8,  /* seq -> u64 current_allocated_size, u64 recommended_working_set */

    /* ring 0 (command buffer) */
    MTLV_OP_CB_BEGIN         = 16, /* cb_seq, status_slot */
    MTLV_OP_ENC_COMPUTE      = 17, /* concurrent (0/1) */
    MTLV_OP_SET_PIPELINE     = 18, /* pipe_id */
    MTLV_OP_SET_BUFFER       = 19, /* index, res, u64 offset */
    MTLV_OP_SET_BYTES        = 20, /* index, len, bytes (padded) */
    MTLV_OP_SET_TG_MEM       = 21, /* index, len */
    MTLV_OP_DISPATCH         = 22, /* tg[3], tptg[3] */
    MTLV_OP_BARRIER          = 23, /* - (MTLBarrierScopeBuffers) */
    MTLV_OP_ENC_BLIT         = 24, /* - */
    MTLV_OP_BLIT_COPY        = 25, /* src_res, dst_res, u64 src_off, u64 dst_off, u64 size */
    MTLV_OP_BLIT_FILL        = 26, /* res, value, u64 off, u64 len */
    MTLV_OP_ENC_END          = 27, /* - */
    MTLV_OP_EVENT_SIGNAL     = 28, /* event_id, pad, u64 value */
    MTLV_OP_EVENT_WAIT       = 29, /* event_id, pad, u64 value */
};

enum mtlv_object_type { MTLV_OBJ_LIBRARY = 1, MTLV_OBJ_PIPELINE = 2, MTLV_OBJ_EVENT = 3 };
enum mtlv_const_type  { MTLV_CONST_SHORT = 1, MTLV_CONST_INT = 2, MTLV_CONST_BOOL = 3 };

struct mtlv_pipeline_info {
    uint32_t max_total_threads_per_threadgroup;
    uint32_t thread_execution_width;
    uint32_t static_threadgroup_memory_length;
    uint32_t pad;
};

#endif
