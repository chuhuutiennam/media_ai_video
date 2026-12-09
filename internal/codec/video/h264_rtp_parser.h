#pragma once
#include "h264_access_unit.h"
#include <cstddef>
#include <cstdint>
#include <vector>

enum class ParseStatus {
    OK,
    EmptyPayload,
    PacketGap,
    DropFragment,
    InvalidStapA,
    InvalidFuA,
    SizeExceeded,
};

class H264RtpParser {
public:
    // infer_au_boundary: ngoài marker / timestamp đổi (RFC 6184), còn đóng AU khi slice mở đầu picture
    // mới (first_mb_in_slice = 0) tới sau slice của AU hiện tại — cho nguồn không bật marker và giữ
    // nguyên RTP timestamp (MF). Chỉ áp dụng tới khi luồng gửi gói marker đầu tiên: luồng có marker
    // ráp AU đúng như RFC 6184.
    // merge_param_sets: AU không có slice, chỉ gồm SPS/PPS — vd. MF bật marker trên gói SPS, PPS đứng riêng —
    // không ra decoder riêng (libavcodec "no frame!"); mọi SPS/PPS trong cache (theo id) đứng đầu AU kế tiếp có
    // NAL khác AUD, sau AUD nếu có. Áp dụng cả khi AU đóng theo marker lẫn timestamp đổi. AU chỉ có AUD/SEI/...,
    // hay có SPS/PPS không vào được cache (không đọc được id, cache đầy), ra decoder như cũ. false: như trước khi có
    // tính năng — kể cả nhánh hết chờ IDR (SPS + PPS cuối cùng, tính vào max_access_unit_size).
    explicit H264RtpParser(
        size_t max_nalu_size        = 2 * 1024 * 1024,
        size_t max_access_unit_size = 8 * 1024 * 1024,
        bool   infer_au_boundary    = true,
        bool   merge_param_sets     = true);

    ParseStatus Push(
        uint16_t       sequence,
        uint32_t       timestamp,
        bool           marker,
        const uint8_t* payload,
        size_t         payload_size);

    void NotifyPacketLoss(uint16_t expected_seq, uint16_t received_seq);

    bool HasAccessUnit() const;
    bool PopAccessUnit(H264AccessUnit& out);

    void Reset();

    // Số liệu mất gói (Reset() xoá về 0).
    // SeqGaps: số lần sequence RTP không liên tục khi Push.
    uint64_t SeqGaps() const { return seq_gaps_; }
    // WaitIdrDrops: số AU đã ghép xong nhưng bị bỏ vì đang chờ IDR
    // (không tính AU hỏng trực tiếp do mất gói).
    uint64_t WaitIdrDrops() const { return wait_idr_drops_; }
    // WaitIdrEpisodes: số lần chuyển sang chờ IDR do mất gói/AU hỏng
    // (không tính lần chờ IDR đầu stream).
    uint64_t WaitIdrEpisodes() const { return wait_idr_episodes_; }
    // WaitingForIdr: đang bỏ mọi slice cho tới IDR (kể cả lúc đầu stream).
    bool     WaitingForIdr() const { return wait_for_idr_; }
    // InferredAuBoundaries: số AU đưa ra decoder nhờ đóng theo slice header (không có marker /
    // timestamp đổi), không tính AU rỗng (slice bị bỏ khi chờ IDR).
    uint64_t InferredAuBoundaries() const { return inferred_au_boundaries_; }
    // ParamSetMerges: số AU không có slice, chỉ gồm SPS/PPS, không đưa riêng ra decoder (merge_param_sets).
    uint64_t ParamSetMerges() const { return param_set_merges_; }

private:
    bool        InferenceActive() const { return infer_au_boundary_ && !marker_seen_; }
    void        AddNAL(uint32_t ts, const uint8_t* nalu, size_t size);
    void        BeginSlice(uint32_t ts, uint8_t nal_type, const uint8_t* rest, size_t rest_size);
    bool        DeferNAL(const uint8_t* nalu, size_t size);
    void        ClearPending();
    void        DrainPending();
    void        AppendNAL(const uint8_t* nalu, size_t size);
    void        FlushCurrentAccessUnit();
    void        StartAccessUnit(uint32_t ts);
    void        AbortFuA();
    void        MarkCurrentAUCorrupted();
    bool        StoreParamSet(const uint8_t* nal, size_t size);
    bool        CacheParamSet(const uint8_t* nal, size_t size);
    void        AppendCachedParamSets();
    void        AppendParamSetsForIDR();

    ParseStatus HandleSingleNal(uint16_t seq, uint32_t ts, bool marker,
                                const uint8_t* payload, size_t size);
    ParseStatus HandleFuA(uint16_t seq, uint32_t ts, bool marker,
                          const uint8_t* payload, size_t size);
    ParseStatus HandleStapA(uint16_t seq, uint32_t ts, bool marker,
                            const uint8_t* payload, size_t size);

    size_t max_nalu_size_;
    size_t max_access_unit_size_;
    bool   infer_au_boundary_;
    bool   merge_param_sets_;

    // Suy ranh giới AU: tắt từ gói marker đầu tiên. pending_nals_: NAL không phải slice (SEI, SPS,
    // PPS, AUD, 13–18) tới sau slice của AU hiện tại, chờ slice kế tiếp quyết định thuộc AU nào.
    bool                              marker_seen_   = false;
    std::vector<std::vector<uint8_t>> pending_nals_;
    size_t                            pending_bytes_ = 0;

    // merge_param_sets_: AU vừa đóng chỉ có SPS/PPS (đều đã vào cache) không ra decoder; NAL đầu tiên không phải
    // AUD của AU sau được ghép mọi SPS/PPS trong cache trước nó (AppendCachedParamSets). Xoá khi chuyển sang chờ IDR:
    // IDR được ghép cả cache khi hết chờ.
    bool                              insert_param_sets_ = false;

    // FU-A reassembly state
    std::vector<uint8_t> fu_buffer_;
    bool                 fu_in_progress_  = false;
    uint16_t             expected_fu_seq_ = 0;

    // Access Unit accumulation state
    uint32_t       current_timestamp_ = 0;
    bool           has_timestamp_     = false;
    H264AccessUnit current_au_;

    // merge_param_sets_ — SPS/PPS cache theo (loại, id): seq_parameter_set_id / pic_parameter_set_id đọc bằng ue(v),
    // mỗi id bản sau cùng (giữ vị trí lần đến đầu), ≤ 32 SPS + 256 PPS, tổng byte ≤ max_access_unit_size. SPS/PPS không
    // đọc được id (cụt) không vào cache. Ghép vào đầu IDR khi hết chờ IDR, và vào AU sau một AU chỉ có SPS/PPS.
    struct CachedParamSet {
        uint8_t              nal_type;
        uint32_t             id;
        std::vector<uint8_t> nal;
    };
    std::vector<CachedParamSet> param_sets_;
    size_t                      param_set_bytes_ = 0;
    // !merge_param_sets_ — như trước khi có tính năng: SPS / PPS cuối cùng (mọi id, kể cả bản cụt), ghép vào đầu IDR
    // khi hết chờ IDR và tính vào max_access_unit_size.
    std::vector<uint8_t> last_sps_;
    std::vector<uint8_t> last_pps_;

    // IDR / loss recovery state
    bool wait_for_idr_ = true;

    // RTP sequence tracking for gap detection
    bool     seq_initialized_   = false;
    uint16_t next_expected_seq_ = 0;

    // Loss counters
    uint64_t seq_gaps_          = 0;
    uint64_t wait_idr_drops_    = 0;
    uint64_t wait_idr_episodes_ = 0;
    uint64_t inferred_au_boundaries_ = 0;
    uint64_t param_set_merges_       = 0;

    std::vector<H264AccessUnit> ready_aus_;
};
