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
    explicit H264RtpParser(
        size_t max_nalu_size        = 2 * 1024 * 1024,
        size_t max_access_unit_size = 8 * 1024 * 1024,
        bool   infer_au_boundary    = true);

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

    ParseStatus HandleSingleNal(uint16_t seq, uint32_t ts, bool marker,
                                const uint8_t* payload, size_t size);
    ParseStatus HandleFuA(uint16_t seq, uint32_t ts, bool marker,
                          const uint8_t* payload, size_t size);
    ParseStatus HandleStapA(uint16_t seq, uint32_t ts, bool marker,
                            const uint8_t* payload, size_t size);

    size_t max_nalu_size_;
    size_t max_access_unit_size_;
    bool   infer_au_boundary_;

    // Suy ranh giới AU: tắt từ gói marker đầu tiên. pending_nals_: NAL không phải slice (SEI, SPS,
    // PPS, AUD, 13–18) tới sau slice của AU hiện tại, chờ slice kế tiếp quyết định thuộc AU nào.
    bool                              marker_seen_   = false;
    std::vector<std::vector<uint8_t>> pending_nals_;
    size_t                            pending_bytes_ = 0;

    // FU-A reassembly state
    std::vector<uint8_t> fu_buffer_;
    bool                 fu_in_progress_  = false;
    uint16_t             expected_fu_seq_ = 0;

    // Access Unit accumulation state
    uint32_t       current_timestamp_ = 0;
    bool           has_timestamp_     = false;
    H264AccessUnit current_au_;

    // SPS/PPS parameter set cache
    std::vector<uint8_t> sps_;
    std::vector<uint8_t> pps_;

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

    std::vector<H264AccessUnit> ready_aus_;
};
