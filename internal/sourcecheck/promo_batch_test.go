package sourcecheck

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
)

func buildMP3Fixture(id3Size int, mpegByte3 byte, mpegByte4 byte, frames int) []byte {
	var buf bytes.Buffer
	if id3Size > 0 {
		buf.WriteString("ID3")
		buf.Write([]byte{3, 0, 0})
		// Syncsafe integer
		buf.Write([]byte{
			byte((id3Size >> 21) & 0x7f),
			byte((id3Size >> 14) & 0x7f),
			byte((id3Size >> 7) & 0x7f),
			byte(id3Size & 0x7f),
		})
		buf.Write(bytes.Repeat([]byte{0x41}, id3Size))
	}
	// MPEG1 Layer III, 128kbps (bi=9 -> 0x90)
	// frame size = 144000*128/44100 = 417 bytes (for 44.1kHz)
	// or 144000*128/48000 = 384 bytes (for 48kHz)
	// or MPEG2 Layer III 22.05kHz: 72000*64/22050 = 208 bytes
	header := [4]byte{0xff, 0xfb, mpegByte3, mpegByte4}
	size, _, _, _ := mp3Frame(header[:])
	if size == 0 {
		panic("invalid test mp3 header")
	}
	frame := make([]byte, size)
	copy(frame[:4], header[:])
	for i := 0; i < frames; i++ {
		buf.Write(frame)
	}
	return buf.Bytes()
}

func TestPromoAudioPhysicalChecks(t *testing.T) {
	// 1. Joint Stereo (mode=1 -> byte3=0x44), 44.1kHz (sr=0 -> byte2=0x90), 128kbps: should pass.
	normal := buildMP3Fixture(0, 0x90, 0x44, 10)
	var out ResourceResult
	identifyAudio(normal, &out)
	if out.Status != "recognized_audio" || out.Channels != 2 || out.SampleRateHz != 44100 {
		t.Fatalf("unexpected normal mp3 parse: %+v", out)
	}
	assessPromoAndSize(nil, &out)
	if out.PromoDetected {
		t.Fatalf("joint stereo 44.1kHz should not be flagged as promo: %+v", out)
	}

	// 2. Single Channel / Mono (mode=3 -> byte3=0xc4): must be flagged as promo.
	mono := buildMP3Fixture(0, 0x90, 0xc4, 10)
	out = ResourceResult{}
	identifyAudio(mono, &out)
	if out.Channels != 1 {
		t.Fatalf("expected mono channel=1, got %d", out.Channels)
	}
	assessPromoAndSize(nil, &out)
	if !out.PromoDetected || out.ReasonCode != "suspected_promo_audio" {
		t.Fatalf("expected mono promo detection, got %+v", out)
	}
	if got := ClassifyResult(Result{Initialization: "ok", Resolution: "ok", Resource: out}); got != OutcomePromo {
		t.Fatalf("expected OutcomePromo, got %s", got)
	}
}

func TestPayloadSHA256SkipsLargeID3v2(t *testing.T) {
	// 200 KiB ID3v2 cover + same audio payload frames -> PayloadSHA256 must match.
	a := buildMP3Fixture(200<<10, 0x90, 0x44, 200)
	b := buildMP3Fixture(1024, 0x90, 0x44, 200)
	// Mutate ID3 content in b so full-file SHA256 differs.
	b[12] = 0x5a

	wa := audioPayloadWindow(a, "mp3")
	wb := audioPayloadWindow(b, "mp3")
	if len(wa) == 0 || len(wb) == 0 {
		t.Fatal("expected non-empty audio payload windows")
	}
	if digest(wa) != digest(wb) {
		t.Fatal("expected identical PayloadSHA256 after skipping different ID3v2 headers")
	}
}

func TestDurationNilSizeMismatch(t *testing.T) {
	out := ResourceResult{
		Status:        "recognized_audio",
		Channels:      2,
		SampleRateHz:  44100,
		Complete:      true,
		Bytes:         60 * 1024, // 60 KiB
		ContentLength: 60 * 1024,
	}
	expected := int64(240_000) // 4 minutes -> ~2 kbps, way below 32 kbps
	assessPromoAndSize(&expected, &out)
	if !out.PromoDetected || out.ReasonCode != "suspected_size_mismatch" {
		t.Fatalf("expected suspected_size_mismatch, got %+v", out)
	}

	// HTTP 206 partial content with Content-Length = slice bytes (171072) and total size = 6000000 must use Content-Range total.
	partial := ResourceResult{
		Status:        "recognized_audio",
		HTTPStatus:    206,
		Channels:      2,
		SampleRateHz:  44100,
		Complete:      false,
		Bytes:         171072,
		ContentLength: 171072,
		ContentRange:  "bytes 0-171071/6000000",
	}
	expectedPartial := int64(212_000) // ~226 kbps based on 6000000 bytes
	assessPromoAndSize(&expectedPartial, &partial)
	if partial.PromoDetected {
		t.Fatalf("HTTP 206 with 6MB total should not trigger suspected_size_mismatch: %+v", partial)
	}
}

func TestBatchJobValidation(t *testing.T) {
	script := []byte("console.log('ok')")
	s := Sample{
		ID:        "s1",
		Platform:  "qq",
		TrackID:   "001",
		Enabled:   true,
		Title:     "t",
		MusicInfo: map[string]any{"source": "tx", "songmid": "001"},
	}
	b := BatchJob{
		Format:       ProtocolVersion,
		ID:           "batch1",
		ScriptPath:   "a.js",
		ScriptSHA256: digest(script),
		Script:       script,
		Samples:      []Sample{s},
		Quality:      "128k",
	}
	if err := b.validate(); err != nil {
		t.Fatalf("valid BatchJob failed: %v", err)
	}
	b.Samples = make([]Sample, MaxBatchSamples+1)
	if err := b.validate(); err == nil {
		t.Fatal("expected error for oversized batch")
	}
}

func TestBlockedHostsTransport(t *testing.T) {
	client := newHTTPClientForHosts([]string{"dead.example.com"})
	req, err := http.NewRequest("GET", "https://dead.example.com/test", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Do(req)
	if err == nil || !strings.Contains(err.Error(), "probe_breaker") {
		t.Fatalf("expected probe_breaker error, got %v", err)
	}
}

func TestFailFastSkippedNotProbeLimited(t *testing.T) {
	r := Result{
		Initialization: "not_run",
		Resolution:     "not_run",
		Resource:       ResourceResult{Status: "not_run", Assessment: "unknown"},
		FailureOrigin:  "source",
		Reason:         "fail_fast_skipped: threshold unreachable",
	}
	finalizeResult(&r)
	if ProbeLimited(r) {
		t.Fatal("fail_fast_skipped must not be marked ProbeLimited")
	}
	if got := ClassifyResult(r); got != OutcomeFailed {
		t.Fatalf("expected OutcomeFailed, got %s", got)
	}
}
