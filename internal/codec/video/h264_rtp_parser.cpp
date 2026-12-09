#include "h264_rtp_parser.h"

static constexpr uint8_t kStartCode[4] = {0x00, 0x00, 0x00, 0x01};

static void AppendAnnexB(std::vector<uint8_t>& buf, const uint8_t* nalu, size_t size) {
    buf.insert(buf.end(), kStartCode, kStartCode + 4);
    buf.insert(buf.end(), nalu, nalu + size);
}

static bool IsSlice(uint8_t nal_type) { return nal_type >= 1 && nal_type <= 5; }

// Slice đầu của một picture: slice (1, 2 = data partition A, 5) có first_mb_in_slice = 0 — ue(v) bằng 0
// khi bit đầu sau header NAL là 1. rest: các byte sau header NAL. Không hỗ trợ thứ tự slice tuỳ ý (ASO),
// redundant picture và mảnh FU-A đầu không có byte payload: hiếm, và chỉ dùng khi nguồn không bật marker.
static bool FirstSliceOfPicture(uint8_t nal_type, const uint8_t* rest, size_t rest_size) {
    return (nal_type == 1 || nal_type == 2 || nal_type == 5) && rest_size > 0 && (rest[0] & 0x80) != 0;
}

// NAL có thể đứng trước slice đầu của AU mới (H.264 7.4.1.2.3): SEI, SPS, PPS, AUD, SPS extension, 14–18.
// Đứng sau slice thì chưa biết thuộc AU nào: hợp lệ giữa các slice của cùng picture, hoặc mở AU mới.
static bool MayPrefixAccessUnit(uint8_t nal_type) {
    return (nal_type >= 6 && nal_type <= 9) || (nal_type >= 13 && nal_type <= 18);
}

// ParamSetId đọc id của SPS (seq_parameter_set_id, sau profile_idc, cờ constraint, level_idc) hay PPS
// (pic_parameter_set_id, đầu payload): ue(v). Byte chống giả start code (00 00 03) không đứng trước id hợp lệ được
// (cần profile_idc, level_idc bằng 0, hoặc id ≥ 2^16). false: thiếu byte, id ngoài phạm vi (SPS ≤ 31, PPS ≤ 255).
static bool ParamSetId(const uint8_t* nal, size_t size, uint32_t* id) {
    const uint8_t type = nal[0] & 0x1F;
    size_t       bit   = (type == 7 ? 4 : 1) * 8;
    const size_t end   = size * 8;
    auto next = [&](uint32_t* b) {
        if (bit >= end) return false;
        *b = (nal[bit / 8] >> (7 - bit % 8)) & 1;
        bit++;
        return true;
    };
    uint32_t b     = 0;
    int      zeros = 0;
    for (;;) {
        if (!next(&b)) return false;
        if (b) break;
        if (++zeros > 8) return false; // id ≤ 255 cần ≤ 8 bit 0 đứng đầu
    }
    uint32_t value = 0;
    for (int i = 0; i < zeros; i++) {
        if (!next(&b)) return false;
        value = (value << 1) | b;
    }
    *id = (1u << zeros) - 1 + value;
    return *id <= (type == 7 ? 31u : 255u);
}

H264RtpParser::H264RtpParser(size_t max_nalu_size, size_t max_access_unit_size, bool infer_au_boundary,
                             bool merge_param_sets)
    : max_nalu_size_(max_nalu_size)
    , max_access_unit_size_(max_access_unit_size)
    , infer_au_boundary_(infer_au_boundary)
    , merge_param_sets_(merge_param_sets)
{}

ParseStatus H264RtpParser::Push(
    uint16_t seq, uint32_t ts, bool marker,
    const uint8_t* payload, size_t payload_size)
{
    if (!payload || payload_size == 0) return ParseStatus::EmptyPayload;

    if (!seq_initialized_) {
        seq_initialized_   = true;
        next_expected_seq_ = seq;
    } else if (seq != next_expected_seq_) {
        seq_gaps_++;
        NotifyPacketLoss(next_expected_seq_, seq);
    }
    next_expected_seq_ = static_cast<uint16_t>(seq + 1);

    uint8_t nal_type = payload[0] & 0x1F;

    const bool supported = (nal_type >= 1 && nal_type <= 24) || nal_type == 28;
    ParseStatus st = ParseStatus::OK; // unsupported types ignored
    if (nal_type >= 1 && nal_type <= 23)  st = HandleSingleNal(seq, ts, marker, payload, payload_size);
    else if (nal_type == 24)              st = HandleStapA(seq, ts, marker, payload, payload_size);
    else if (nal_type == 28)              st = HandleFuA(seq, ts, marker, payload, payload_size);

    // Nguồn có bật marker: từ đây chỉ đóng AU theo marker / timestamp đổi như RFC 6184. Chỉ tính gói
    // H.264 hợp lệ: một gói rác có marker không được tắt suy ranh giới cho cả cuộc gọi.
    if (marker && supported && st == ParseStatus::OK) marker_seen_ = true;
    return st;
}

void H264RtpParser::NotifyPacketLoss(uint16_t /*expected_seq*/, uint16_t /*received_seq*/) {
    AbortFuA();
    MarkCurrentAUCorrupted();
}

bool H264RtpParser::HasAccessUnit() const {
    return !ready_aus_.empty();
}

bool H264RtpParser::PopAccessUnit(H264AccessUnit& out) {
    if (ready_aus_.empty()) return false;
    out = std::move(ready_aus_.front());
    ready_aus_.erase(ready_aus_.begin());
    return true;
}

void H264RtpParser::Reset() {
    fu_buffer_.clear();
    fu_in_progress_    = false;
    expected_fu_seq_   = 0;
    current_timestamp_ = 0;
    has_timestamp_     = false;
    current_au_        = H264AccessUnit{};
    param_sets_.clear();
    param_set_bytes_   = 0;
    last_sps_.clear();
    last_pps_.clear();
    wait_for_idr_      = true;
    seq_initialized_   = false;
    next_expected_seq_ = 0;
    ready_aus_.clear();
    seq_gaps_          = 0;
    wait_idr_drops_    = 0;
    wait_idr_episodes_ = 0;
    inferred_au_boundaries_ = 0;
    param_set_merges_       = 0;
    marker_seen_       = false;
    ClearPending();
    insert_param_sets_ = false;
}

// AddNAL ghép một NAL đủ (gói đơn hoặc trong STAP-A) vào AU hiện tại; AU đã mở (has_timestamp_).
void H264RtpParser::AddNAL(uint32_t ts, const uint8_t* nalu, size_t size) {
    uint8_t nal_type = nalu[0] & 0x1F;
    if (IsSlice(nal_type))          BeginSlice(ts, nal_type, nalu + 1, size - 1);
    else if (DeferNAL(nalu, size))  return;
    AppendNAL(nalu, size);
}

// BeginSlice gọi trước khi ghép một slice (với FU-A: ở mảnh đầu). Chưa có marker / timestamp đổi mà
// slice mở đầu picture mới tới sau slice của AU hiện tại → nguồn không bật marker: đóng AU cũ, mở AU
// mới cùng ts. Rồi NAL đang chờ (pending_nals_) vào AU chứa slice này: AU mới nếu là picture mới, AU
// hiện tại nếu cùng picture.
void H264RtpParser::BeginSlice(uint32_t ts, uint8_t nal_type, const uint8_t* rest, size_t rest_size) {
    if (InferenceActive() && has_timestamp_ && current_au_.has_vcl &&
        FirstSliceOfPicture(nal_type, rest, rest_size)) {
        const size_t ready = ready_aus_.size();
        FlushCurrentAccessUnit();
        if (ready_aus_.size() > ready) inferred_au_boundaries_++;
        StartAccessUnit(ts);
    }
    DrainPending(); // cùng picture: NAL đang chờ vào AU hiện tại (AU mới đã nhận ở StartAccessUnit)
}

void H264RtpParser::DrainPending() {
    // Chuyển ra biến cục bộ: AppendNAL có thể đánh dấu AU hỏng, việc đó xoá pending_nals_.
    std::vector<std::vector<uint8_t>> pending;
    pending.swap(pending_nals_);
    pending_bytes_ = 0;
    for (const auto& nal : pending) AppendNAL(nal.data(), nal.size());
}

// DeferNAL giữ NAL không phải slice tới sau slice của AU hiện tại khi đang suy ranh giới AU: slice kế
// tiếp mới biết nó thuộc AU nào (BeginSlice). Nếu AU hiện tại đóng theo marker / timestamp đổi trước
// slice đó, NAL đang chờ sang AU sau: không AU nào chỉ có SEI/SPS/PPS. SPS/PPS vẫn vào cache ngay.
// Trả false nếu không giữ (caller ghép ngay).
bool H264RtpParser::DeferNAL(const uint8_t* nalu, size_t size) {
    uint8_t nal_type = nalu[0] & 0x1F;
    if (!InferenceActive() || !has_timestamp_ || !current_au_.has_vcl || !MayPrefixAccessUnit(nal_type) ||
        size > max_nalu_size_) {
        return false;
    }
    if (nal_type == 7 || nal_type == 8) StoreParamSet(nalu, size); // cả khi tràn bên dưới: IDR sau dùng bản mới
    if (pending_bytes_ + 4 + size > max_access_unit_size_) { // NAL chờ không giới hạn → AU hỏng, chờ IDR
        MarkCurrentAUCorrupted();
        return true;
    }
    pending_nals_.emplace_back(nalu, nalu + size);
    pending_bytes_ += 4 + size;
    return true;
}

void H264RtpParser::ClearPending() {
    pending_nals_.clear();
    pending_bytes_ = 0;
}

void H264RtpParser::AppendNAL(const uint8_t* nalu, size_t size) {
    if (size == 0) return;

    uint8_t nal_type = nalu[0] & 0x1F;
    bool    is_sps   = (nal_type == 7);
    bool    is_pps   = (nal_type == 8);
    bool    is_idr   = (nal_type == 5);

    if (size > max_nalu_size_) {
        MarkCurrentAUCorrupted();
        return;
    }

    // AU trước chỉ có SPS/PPS (FlushCurrentAccessUnit không đưa ra decoder): mọi SPS/PPS trong cache, lấy trước khi
    // NAL này cập nhật cache, đứng đầu AU này — sau AUD (AUD phải là NAL đầu AU), trước NAL khác, kể cả SPS/PPS riêng
    // của AU này (mới hơn, đứng sau nên decoder dùng bản mới). Không chờ IDR ở đây: cờ bị xoá khi chuyển sang chờ IDR
    // (MarkCurrentAUCorrupted, Reset).
    if (insert_param_sets_ && has_timestamp_ && nal_type != 9) {
        insert_param_sets_ = false;
        AppendCachedParamSets();
    }

    const bool uncached = (is_sps || is_pps) && !StoreParamSet(nalu, size);
    // AU vừa bị bỏ trong gói này (NAL trước đó làm AU quá lớn): bỏ phần còn lại của gói. Ghép tiếp vào
    // AU đã bỏ thì một slice IDR sẽ làm parser thôi chờ IDR dù chính IDR đó bị xoá ở AU sau.
    if (!has_timestamp_) return;
    if (nal_type >= 1 && nal_type <= 5) current_au_.has_vcl = true;

    if (wait_for_idr_) {
        if (is_sps || is_pps) return; // cache only, emit on IDR
        if (!is_idr) {                // drop until IDR
            if (nal_type >= 1 && nal_type <= 4) current_au_.wait_idr_dropped = true; // slice
            return;
        }

        // IDR: ghép SPS/PPS đã nhận để decoder khởi tạo
        wait_for_idr_ = false;
        AppendParamSetsForIDR();
    }

    // SPS/PPS ghép từ cache không tính: cache đã giới hạn riêng; tính vào thì IDR sát giới hạn bị bỏ chỉ vì ghép.
    if (current_au_.data.size() - current_au_.inserted_bytes + 4 + size > max_access_unit_size_) {
        MarkCurrentAUCorrupted();
        return;
    }

    if (is_idr) current_au_.key_frame = true;
    if (!is_sps && !is_pps) current_au_.has_non_param_set = true;
    if (uncached) current_au_.has_uncached_param_set = true;
    AppendAnnexB(current_au_.data, nalu, size);
}

void H264RtpParser::FlushCurrentAccessUnit() {
    if (!has_timestamp_) return;
    if (current_au_.wait_idr_dropped) wait_idr_drops_++;
    if (merge_param_sets_ && !current_au_.has_vcl && !current_au_.has_non_param_set &&
        !current_au_.has_uncached_param_set && !current_au_.data.empty() && !current_au_.corrupted) {
        // AU không có slice, chỉ SPS/PPS (MF bật marker trên gói SPS, PPS đứng riêng): đưa riêng thì libavcodec
        // báo "no frame!" và decode_errors tăng. SPS/PPS của nó đã vào cache (AppendNAL): AU sau được ghép cả cache.
        insert_param_sets_ = true;
        param_set_merges_++;
    } else if (!current_au_.data.empty() && !current_au_.corrupted) {
        ready_aus_.push_back(std::move(current_au_));
    }
    current_au_    = H264AccessUnit{};
    has_timestamp_ = false;
}

void H264RtpParser::StartAccessUnit(uint32_t ts) {
    current_timestamp_        = ts;
    has_timestamp_            = true;
    current_au_.rtp_timestamp = ts;
    current_au_.key_frame     = false;
    current_au_.corrupted     = false;
    current_au_.wait_idr_dropped = false;
    current_au_.has_vcl       = false;
    current_au_.has_non_param_set = false;
    current_au_.has_uncached_param_set = false;
    current_au_.inserted_bytes = 0;
    current_au_.data.clear();
    // NAL đang chờ (tới sau slice của AU trước, rồi AU đó đóng theo marker / timestamp đổi / slice đầu
    // picture mới) đứng đầu AU này, trước NAL của chính nó: giữ thứ tự đến, SPS/PPS mới nhất ghép sau cùng.
    DrainPending();
}

void H264RtpParser::AbortFuA() {
    fu_buffer_.clear();
    fu_in_progress_ = false;
}

void H264RtpParser::MarkCurrentAUCorrupted() {
    current_au_    = H264AccessUnit{};
    has_timestamp_ = false;
    ClearPending();
    insert_param_sets_ = false; // IDR sau được ghép cả cache SPS/PPS khi hết chờ IDR (AppendNAL)
    if (!wait_for_idr_) wait_idr_episodes_++;
    wait_for_idr_  = true; // DROP_UNTIL_IDR policy (luôn áp dụng)
}

// StoreParamSet ghi nhớ SPS/PPS vừa nhận: merge_param_sets_ → cache theo id (false nếu không vào được, AU chứa nó
// ra decoder như cũ); tắt → như trước khi có tính năng, bản cuối cùng mỗi loại.
bool H264RtpParser::StoreParamSet(const uint8_t* nal, size_t size) {
    if (merge_param_sets_) return CacheParamSet(nal, size);
    ((nal[0] & 0x1F) == 7 ? last_sps_ : last_pps_).assign(nal, nal + size);
    return true;
}

// AppendParamSetsForIDR ghép SPS/PPS vào đầu IDR khi hết chờ IDR (đầu luồng, sau mất gói): merge_param_sets_ → mọi
// id trong cache (không tính vào max_access_unit_size); tắt → như trước, SPS + PPS cuối cùng, tính vào giới hạn.
void H264RtpParser::AppendParamSetsForIDR() {
    if (merge_param_sets_) {
        AppendCachedParamSets();
        return;
    }
    if (!last_sps_.empty()) AppendAnnexB(current_au_.data, last_sps_.data(), last_sps_.size());
    if (!last_pps_.empty()) AppendAnnexB(current_au_.data, last_pps_.data(), last_pps_.size());
}

// CacheParamSet ghi SPS/PPS vào cache theo (loại, id): cùng id thì thay bản cũ tại chỗ. false — không đọc được id
// (cụt), hay tổng byte cache vượt max_access_unit_size: không đổi cache (giữ bản tốt trước đó).
bool H264RtpParser::CacheParamSet(const uint8_t* nal, size_t size) {
    uint32_t id = 0;
    if (!ParamSetId(nal, size, &id)) return false;
    const uint8_t type = nal[0] & 0x1F;
    for (auto& p : param_sets_) {
        if (p.nal_type == type && p.id == id) {
            const size_t total = param_set_bytes_ - p.nal.size() + size;
            if (total > max_access_unit_size_) return false;
            param_set_bytes_ = total;
            p.nal.assign(nal, nal + size);
            return true;
        }
    }
    if (param_set_bytes_ + size > max_access_unit_size_) return false;
    param_sets_.push_back(CachedParamSet{type, id, std::vector<uint8_t>(nal, nal + size)});
    param_set_bytes_ += size;
    return true;
}

// AppendCachedParamSets ghép mọi SPS rồi mọi PPS trong cache (PPS tham chiếu SPS; trong mỗi loại theo lần đến đầu
// của id, không theo thứ tự đến tuyệt đối) vào AU hiện tại; không tính vào max_access_unit_size (inserted_bytes).
void H264RtpParser::AppendCachedParamSets() {
    const size_t before = current_au_.data.size();
    for (uint8_t type : {uint8_t(7), uint8_t(8)}) {
        for (const auto& p : param_sets_) {
            if (p.nal_type == type) AppendAnnexB(current_au_.data, p.nal.data(), p.nal.size());
        }
    }
    current_au_.inserted_bytes += current_au_.data.size() - before;
}

// ── packet type handlers ──────────────────────────────────────────────────────

ParseStatus H264RtpParser::HandleSingleNal(
    uint16_t /*seq*/, uint32_t ts, bool marker,
    const uint8_t* payload, size_t size)
{
    if (fu_in_progress_) AbortFuA();
    if (has_timestamp_ && ts != current_timestamp_) FlushCurrentAccessUnit();
    if (!has_timestamp_) StartAccessUnit(ts);
    AddNAL(ts, payload, size);
    if (marker) FlushCurrentAccessUnit();
    return ParseStatus::OK;
}

ParseStatus H264RtpParser::HandleFuA(
    uint16_t seq, uint32_t ts, bool marker,
    const uint8_t* payload, size_t size)
{
    if (size < 2) return ParseStatus::InvalidFuA;

    uint8_t fu_indicator = payload[0];
    uint8_t fu_header    = payload[1];
    bool    start        = (fu_header >> 7) & 1;
    bool    end          = (fu_header >> 6) & 1;
    uint8_t recon_nal    = (fu_indicator & 0xE0) | (fu_header & 0x1F);

    // max_nalu_size_ được kiểm tra trước MỖI lần ghép mảnh, không đợi mảnh cuối:
    // mảnh cuối có thể không bao giờ đến, khi đó fu_buffer_ sẽ tăng không giới hạn.
    // Vượt giới hạn → bỏ NAL và AU hiện tại, chờ IDR (như NAL quá lớn trong AppendNAL).
    if (start) {
        AbortFuA(); // discard any incomplete prior fragment
        if (has_timestamp_ && ts != current_timestamp_) FlushCurrentAccessUnit();
        if (!has_timestamp_) StartAccessUnit(ts);
        // Slice: quyết định ranh giới AU ngay ở mảnh đầu (byte đầu sau header NAL nằm trong mảnh này),
        // AU trước ra decoder khi slice của frame sau vừa bắt đầu, không đợi hết các mảnh.
        if (IsSlice(fu_header & 0x1F)) BeginSlice(ts, fu_header & 0x1F, payload + 2, size - 2);

        if (size - 1 > max_nalu_size_) { // 1 byte NAL header dựng lại + phần payload
            MarkCurrentAUCorrupted();
            return ParseStatus::SizeExceeded;
        }
        fu_buffer_.push_back(recon_nal);
        if (size > 2) fu_buffer_.insert(fu_buffer_.end(), payload + 2, payload + size);
        fu_in_progress_  = true;
        expected_fu_seq_ = static_cast<uint16_t>(seq + 1);
    } else {
        if (!fu_in_progress_) {
            // Mid-fragment arrived without a start → previous start was lost
            MarkCurrentAUCorrupted();
            return ParseStatus::DropFragment;
        }
        if (seq != expected_fu_seq_) {
            AbortFuA();
            MarkCurrentAUCorrupted();
            return ParseStatus::PacketGap;
        }
        if (size - 2 > max_nalu_size_ - fu_buffer_.size()) { // fu_buffer_.size() <= max_nalu_size_
            AbortFuA();
            MarkCurrentAUCorrupted();
            return ParseStatus::SizeExceeded;
        }
        if (size > 2) fu_buffer_.insert(fu_buffer_.end(), payload + 2, payload + size);
        expected_fu_seq_ = static_cast<uint16_t>(seq + 1);
    }

    if (end && fu_in_progress_) {
        fu_in_progress_ = false;
        if (IsSlice(fu_buffer_[0] & 0x1F) || !DeferNAL(fu_buffer_.data(), fu_buffer_.size())) {
            AppendNAL(fu_buffer_.data(), fu_buffer_.size());
        }
        fu_buffer_.clear();
        if (marker) FlushCurrentAccessUnit();
    }

    return ParseStatus::OK;
}

ParseStatus H264RtpParser::HandleStapA(
    uint16_t /*seq*/, uint32_t ts, bool marker,
    const uint8_t* payload, size_t size)
{
    if (fu_in_progress_) AbortFuA();
    if (has_timestamp_ && ts != current_timestamp_) FlushCurrentAccessUnit();
    if (!has_timestamp_) StartAccessUnit(ts);

    size_t offset = 1; // skip STAP-A header byte
    while (offset + 2 <= size) {
        uint16_t nalu_size = (static_cast<uint16_t>(payload[offset]) << 8)
                           |  static_cast<uint16_t>(payload[offset + 1]);
        offset += 2;

        if (nalu_size == 0 || offset + nalu_size > size) {
            MarkCurrentAUCorrupted();
            return ParseStatus::InvalidStapA;
        }

        AddNAL(ts, payload + offset, nalu_size);
        offset += nalu_size;
    }

    if (marker) FlushCurrentAccessUnit();
    return ParseStatus::OK;
}
