package sourcecheck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestBatchRetriesInitializationAndRecordsProbeIssues(t *testing.T) {
	j := fixtureJob(t, `lx.request('https://init.example/').then(
 () => lx.send(lx.EVENT_NAMES.inited,{status:true,sources:{}}),
 () => lx.send(lx.EVENT_NAMES.inited,{status:false,message:'initialization failed'}));`)
	b := BatchJob{Format: j.Format, ID: j.ID, Script: j.Script, ScriptPath: j.ScriptPath, ScriptSHA256: j.ScriptSHA256, Quality: j.Quality, Samples: []Sample{j.Sample, j.Sample}}
	calls := 0
	var output bytes.Buffer
	newClient := func() *http.Client {
		return &http.Client{Transport: testRoundTrip(func(req *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return nil, errors.New("probe_breaker: host blocked")
			}
			return &http.Response{StatusCode: 200, Body: http.NoBody, Header: make(http.Header), Request: req}, nil
		})}
	}
	if err := runBatch(context.Background(), b, &output, "test", newClient); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(&output)
	var first, second Result
	if err := dec.Decode(&first); err != nil {
		t.Fatal(err)
	}
	if err := dec.Decode(&second); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || first.Initialization != "failed" || !ProbeLimited(first) || len(first.HTTP) != 1 || second.Initialization != "unsupported" || ProbeLimited(second) || len(second.HTTP) != 1 {
		t.Fatalf("calls=%d first=%+v second=%+v", calls, first, second)
	}
}

func TestResetDropsLateCallbacksAndResponses(t *testing.T) {
	s := testSession(t)
	old := s.callbackQueue
	s.resetForSample(&http.Client{})
	s.requestKey = "current"
	old.post(func() error { t.Fatal("stale callback ran"); return nil })
	s.bridge("lxOnResponse", map[string]any{"requestKey": "previous"})
	if s.response != nil {
		t.Fatal("accepted previous sample response")
	}
	done := false
	s.post(func() error { done = true; return nil })
	if err := s.pump(func() bool { return done }); err != nil {
		t.Fatal(err)
	}
}

type batchTestRunner struct {
	runnerFunc
	batch func(BatchJob) []Result
}

func (r batchTestRunner) RunBatch(_ context.Context, b BatchJob) []Result { return r.batch(b) }

func TestThresholdAndHostRecoveryAcrossBatches(t *testing.T) {
	manager, _ := sourceFixture(t)
	svc := &Service{Sources: manager, Directory: t.TempDir()}
	batches := 0
	svc.Runner = batchTestRunner{batch: func(b BatchJob) []Result {
		batches++
		if b.MinPositive != 1 || len(b.BlockedHosts) != 0 {
			t.Fatalf("batch %d threshold=%d blocked=%v", batches, b.MinPositive, b.BlockedHosts)
		}
		results := make([]Result, len(b.Samples))
		for i := range results {
			r := resultFor(b.item(i))
			if i < 4 {
				r.HTTP = []map[string]any{{"host": "music.example", "error": "timeout"}}
			} else if i == 4 {
				r.HTTP = []map[string]any{{"host": "music.example", "status": 200}}
			}
			if i == 7 || batches == 2 {
				r.Initialization = "ok"
				r.Resolution = "ok"
				r.Resource.Status = "recognized_audio"
			}
			results[i] = r
		}
		return results
	}}
	p, err := svc.Prepare(context.Background(), RunOptions{Selections: []ScriptSelection{{Path: "test.js", SHA256: digest([]byte("fixture-script")), MinPositive: 2}}})
	if err != nil {
		t.Fatal(err)
	}
	for len(p.samples) < 9 {
		sample := p.samples[0]
		sample.ID = fmt.Sprintf("extra-%d", len(p.samples))
		p.samples = append(p.samples, sample)
	}
	p.report.Samples = p.samples
	p.report.Planned = len(p.samples)
	report, err := p.Run(context.Background())
	if err != nil || batches != 2 || report.Completed != 9 {
		t.Fatalf("batches=%d completed=%d err=%v", batches, report.Completed, err)
	}
}
func TestBatchRetriesConsumedResourceAndIncludesFirstAttemptTime(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 2 {
			time.Sleep(120 * time.Millisecond)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Write(flacFixture(60))
	}))
	defer server.Close()
	j := fixtureJob(t, `lx.on(lx.EVENT_NAMES.request,()=>`+jsJSON(server.URL)+`);lx.send(lx.EVENT_NAMES.inited,{status:true,sources:{tx:{qualitys:['128k']}}});`)
	b := BatchJob{Format: j.Format, ID: j.ID, Script: j.Script, ScriptPath: j.ScriptPath, ScriptSHA256: j.ScriptSHA256, Quality: j.Quality, Samples: []Sample{j.Sample, j.Sample}}
	var output bytes.Buffer
	if err := runBatch(context.Background(), b, &output, "test", server.Client); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(&output)
	var second Result
	for range b.Samples {
		if err := dec.Decode(&second); err != nil {
			t.Fatal(err)
		}
	}
	if second.Resource.Status != "recognized_audio" || second.ElapsedMS < 120 || requests.Load() != 3 {
		t.Fatalf("requests=%d result=%+v", requests.Load(), second)
	}
}

func TestSampleResetClearsScriptCallbacks(t *testing.T) {
	s := testSession(t)
	// Keep the request pending in JS without starting a network operation.
	if err := s.eval("register", `globalThis.ran=false; globalThis.oldTimer=setTimeout(()=>{ran=true},30000);
 const send=__lx_native_send__; __lx_native_send__=(name,data)=>{if(name==='lxRequest')globalThis.oldID=data.requestId;else send(name,data)};
 lx.request('https://example.test',{},()=>{ran=true}); __lx_native_send__=send;`); err != nil {
		t.Fatal(err)
	}
	if err := s.resetForSample(&http.Client{}); err != nil {
		t.Fatal(err)
	}
	if err := s.eval("late", `__lx_fireTimer__(oldTimer);__lx_handleHttpResponse__({requestId:oldID});if(ran)throw Error('stale callback');`); err != nil {
		t.Fatal(err)
	}
}

func TestInitializationAllowsNineSecondReady(t *testing.T) {
	j := fixtureJob(t, `setTimeout(()=>lx.send(lx.EVENT_NAMES.inited,{status:true,sources:{}}),9000);`)
	r := executeJob(context.Background(), j, &http.Client{})
	if r.Initialization != "unsupported" {
		t.Fatalf("expected initialized but unsupported platform: %+v", r)
	}
}
func TestBreakerExpiresAcrossBatches(t *testing.T) {
	manager, _ := sourceFixture(t)
	now := time.Now()
	batches := 0
	svc := &Service{Sources: manager, Directory: t.TempDir(), Now: func() time.Time { return now }}
	svc.Runner = batchTestRunner{batch: func(b BatchJob) []Result {
		batches++
		if (batches == 2) != (len(b.BlockedHosts) == 1) {
			t.Fatalf("batch %d blocked=%v", batches, b.BlockedHosts)
		}
		results := make([]Result, len(b.Samples))
		for i := range results {
			results[i] = resultFor(b.item(i))
			if batches == 1 && i < 4 {
				results[i].HTTP = []map[string]any{{"host": "music.example", "error": "timeout"}}
			}
		}
		if batches == 2 {
			now = now.Add(30 * time.Second)
		}
		return results
	}}
	p, err := svc.Prepare(context.Background(), RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for len(p.samples) < 2*MaxBatchSamples+1 {
		s := p.samples[0]
		s.ID = fmt.Sprintf("extra-%d", len(p.samples))
		p.samples = append(p.samples, s)
	}
	p.report.Samples = p.samples
	p.report.Planned = len(p.samples)
	if _, err := p.Run(context.Background()); err != nil || batches != 3 {
		t.Fatal(err, batches)
	}
}
