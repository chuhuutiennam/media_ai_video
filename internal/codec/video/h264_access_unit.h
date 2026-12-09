#pragma once
#include <cstddef>
#include <cstdint>
#include <vector>

struct H264AccessUnit {
    uint32_t rtp_timestamp = 0;
    bool     key_frame     = false;
    bool     corrupted     = false;
    bool     wait_idr_dropped = false; // có slice bị bỏ vì parser đang chờ IDR
    bool     has_vcl       = false;    // đã có slice (NAL 1–5), kể cả slice bị bỏ khi chờ IDR
    bool     has_non_param_set = false; // đã ghép NAL khác SPS/PPS (kể cả slice, AUD, SEI)
    bool     has_uncached_param_set = false; // có SPS/PPS không vào được cache (không đọc được id / cache đầy)
    size_t   inserted_bytes = 0;        // byte SPS/PPS ghép từ cache (hết chờ IDR, merge_param_sets), ngoài max_access_unit_size
    std::vector<uint8_t> data;
};
