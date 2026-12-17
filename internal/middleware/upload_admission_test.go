// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package middleware

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/membudget"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const testUploadPath = "/projects/p1/briefs/b1/creative-assets"

func uploadReq() *http.Request {
	return httptest.NewRequest(http.MethodPost, testUploadPath, strings.NewReader(`{}`))
}

// flat prices every request the same, whatever it declares. The tests that predate
// size-proportional pricing assert the semaphore's own arithmetic (budget/weight admits N), and
// a flat price is what keeps that arithmetic the thing under test rather than the pricing rule.
func flat(weight int64) func(int64) int64 {
	return func(int64) int64 { return weight }
}

// TestUploadAdmission_BoundsConcurrentUploads is the core proof: the bound BINDS under
// simultaneous load. It does not assert that a constant exists — it drives real concurrent
// requests through the middleware and measures the peak number in flight at once.
//
// The handler blocks until released, so every admitted request is genuinely concurrent rather
// than serialised by chance of scheduling. The expectation (2) is derived from budget/weight,
// which are the middleware's INPUTS here, not from any production constant: the test supplies
// its own budget and weight so it cannot silently agree with a mutated constant.
// noBodyCap disables the declared-oversize arm for tests that are about the SEMAPHORE rather
// than the body cap. Those cases use small synthetic budgets whose weights bear no relation to
// MaxRequestBodyBytes, so applying a real cap to them would refuse requests for a reason the
// test is not making a claim about. The 413 arm has its own coverage against the real chain in
// cmd/campaign-service.
const noBodyCap int64 = 0

func TestUploadAdmission_BoundsConcurrentUploads(t *testing.T) {
	const (
		budget   = 100
		weight   = 40 // -> floor(100/40) = 2 concurrent
		wantPeak = 2
		callers  = 8
	)

	release := make(chan struct{})
	var inFlight, peak int64

	h := UploadAdmission(budget, noBodyCap, flat(weight), 50*time.Millisecond)(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			cur := atomic.AddInt64(&inFlight, 1)
			for {
				old := atomic.LoadInt64(&peak)
				if cur <= old || atomic.CompareAndSwapInt64(&peak, old, cur) {
					break
				}
			}
			<-release
			atomic.AddInt64(&inFlight, -1)
			w.WriteHeader(http.StatusOK)
		}))

	var wg sync.WaitGroup
	codes := make([]int, callers)
	start := make(chan struct{})
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, uploadReq())
			codes[i] = rec.Code
		}()
	}
	close(start)

	// Let the admitted set fill and the rest exhaust their wait, then release.
	time.Sleep(200 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := atomic.LoadInt64(&peak); got > wantPeak {
		t.Errorf("peak concurrent uploads = %d, want at most %d: the admission bound did not bind",
			got, wantPeak)
	}
	if got := atomic.LoadInt64(&peak); got == 0 {
		t.Fatal("no upload was ever admitted; the test proved nothing")
	}

	var ok, shed int
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusServiceUnavailable:
			shed++
		default:
			t.Errorf("unexpected status %d", c)
		}
	}
	if shed == 0 {
		t.Errorf("no request was shed out of %d against a budget admitting %d; "+
			"the bound is not binding under simultaneous load", callers, wantPeak)
	}
	if ok+shed != callers {
		t.Errorf("accounted %d of %d requests", ok+shed, callers)
	}
	t.Logf("peak=%d admitted=%d shed=%d", peak, ok, shed)
}

// TestUploadAdmission_ShedRequestIsNotASuccess is the defect-class guard: a rejected admission
// must never reach the client as a success or as an empty result. If it did, a caller would
// believe an asset was stored when the body was never even read.
func TestUploadAdmission_ShedRequestIsNotASuccess(t *testing.T) {
	const budget, weight = 10, 10

	// Buffered for the reason TestUploadAdmission_NonUploadRoutesAreNotGated gives: the send
	// below is non-blocking, so an unbuffered channel can drop the only signal.
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var handlerCalls int64

	h := UploadAdmission(budget, noBodyCap, flat(weight), 20*time.Millisecond)(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			atomic.AddInt64(&handlerCalls, 1)
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"stored"}`))
		}))

	go func() { h.ServeHTTP(httptest.NewRecorder(), uploadReq()) }()
	<-entered // the only permit is now held

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, uploadReq())
	close(release)

	if rec.Code == http.StatusOK {
		t.Fatalf("shed request returned 200: a refusal surfaced as a success")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	if rec.Body.Len() == 0 {
		t.Error("shed request returned an EMPTY body: a refusal must say so explicitly")
	}

	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("shed body is not the service error shape: %v (%q)", err, rec.Body.String())
	}
	if body["code"] != "503" {
		t.Errorf(`body code = %q, want "503"`, body["code"])
	}
	if body["message"] == "" {
		t.Error("shed body carries no message")
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("shed response has no Retry-After; the caller cannot know it is transient")
	}
	// The shed request must not have reached the handler at all — that is the whole point:
	// the body is never read, so nothing is allocated for it.
	if got := atomic.LoadInt64(&handlerCalls); got != 1 {
		t.Errorf("handler ran %d times, want 1: the shed request reached the handler anyway", got)
	}
}

// TestUploadAdmission_PermitIsReleased proves permits are returned, so saturation is transient
// rather than permanent. Without release, the first N uploads would brick the endpoint forever.
func TestUploadAdmission_PermitIsReleased(t *testing.T) {
	const budget, weight = 10, 10
	h := UploadAdmission(budget, noBodyCap, flat(weight), 20*time.Millisecond)(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))

	for i := range 5 {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, uploadReq())
		if rec.Code != http.StatusOK {
			t.Fatalf("sequential upload %d got %d, want 200: a permit was not released", i, rec.Code)
		}
	}
}

// TestUploadAdmission_NonUploadRoutesAreNotGated guards the availability property: making
// ordinary routes queue behind an upload would turn a memory control into an outage. The single
// permit is held for the whole test, so a gated route would shed.
func TestUploadAdmission_NonUploadRoutesAreNotGated(t *testing.T) {
	const budget, weight = 10, 10

	// Buffered: the handler's send below is non-blocking, so with an unbuffered channel it took
	// the default branch — and parked nothing — whenever the goroutine reached it before this
	// test reached <-entered, which then waited forever (a 10m CI timeout on cs#825). The buffer
	// holds the one signal whichever side arrives first.
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	h := UploadAdmission(budget, noBodyCap, flat(weight), 20*time.Millisecond)(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Only the ONE permit-holding POST parks here. Matching on the path alone would
			// also park the GET probe below, which shares the path — deadlocking the test on
			// its own fixture rather than on anything the middleware does.
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/creative-assets") {
				select {
				case entered <- struct{}{}:
					<-release
				default:
				}
			}
			w.WriteHeader(http.StatusOK)
		}))

	go func() { h.ServeHTTP(httptest.NewRecorder(), uploadReq()) }()
	<-entered
	defer close(release)

	for _, tc := range []struct {
		name   string
		method string
		path   string
	}{
		{"get brief", http.MethodGet, "/projects/p1/briefs/b1"},
		{"list campaigns", http.MethodGet, "/projects/p1/campaigns"},
		{"create audience", http.MethodPost, "/projects/p1/briefs/b1/audiences"},
		{"readyz", http.MethodGet, "/readyz"},
		// Same path, non-POST: only the upload verb is gated.
		{"get creative assets", http.MethodGet, testUploadPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
			if rec.Code != http.StatusOK {
				t.Errorf("%s %s got %d, want 200: a non-upload route was gated by upload admission",
					tc.method, tc.path, rec.Code)
			}
		})
	}
}

// TestUploadAdmission_WaitsBrieflyRatherThanShedingInstantly proves the bounded wait is real:
// a request arriving while a permit is momentarily held should succeed once it frees, not shed
// on contact.
//
// Every step is a handshake, and every wait the test itself does is bounded. The first handler
// blocks on its own first-call flag rather than on whether the test is already receiving: a
// non-blocking send let it skip the block whenever it ran before the test reached the receive,
// and the test then waited for a signal that never came, until go test's timeout. The second
// handler records whether the first had been released by the time it was admitted, so a
// semaphore that let the two overlap fails here instead of passing on the shared 200. The
// permit is released only after the second request has been priced: pricing is the statement
// before sem.Acquire, with nothing that blocks between them, so a second request that started
// late cannot take a free permit and pass without exercising the wait.
func TestUploadAdmission_WaitsBrieflyRatherThanShedingInstantly(t *testing.T) {
	const budget, weight = 10, 10
	// The middleware's wait is generous so scheduling delay under load cannot turn the brief
	// contention into a shed; the claim is that the second request WAITS, not how long.
	const admissionWait = 5 * time.Second
	const stepTimeout = 10 * time.Second

	var calls, priced atomic.Int32
	var overlapped atomic.Bool
	entered := make(chan struct{})
	release := make(chan struct{})
	secondPriced := make(chan struct{})
	price := func(int64) int64 {
		if priced.Add(1) == 2 {
			close(secondPriced) // the second request has reached admission
		}
		return weight
	}
	h := UploadAdmission(budget, noBodyCap, price, admissionWait)(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				close(entered)
				<-release
			} else {
				select {
				case <-release:
				default:
					overlapped.Store(true) // admitted while the first still held the permit
				}
			}
			w.WriteHeader(http.StatusOK)
		}))

	serve := func() <-chan int {
		done := make(chan int, 1)
		go func() {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, uploadReq())
			done <- rec.Code
		}()
		return done
	}
	await := func(done <-chan int, what string) int {
		t.Helper()
		select {
		case code := <-done:
			return code
		case <-time.After(stepTimeout):
			t.Fatalf("%s did not finish within %s", what, stepTimeout)
			return 0
		}
	}

	first := serve()
	select {
	case <-entered:
	case <-time.After(stepTimeout):
		t.Fatalf("the first upload was not admitted within %s", stepTimeout)
	}

	second := serve()
	select {
	case <-secondPriced:
	case <-time.After(stepTimeout):
		close(release)
		t.Fatalf("the second upload did not reach admission within %s", stepTimeout)
	}
	// The second request cannot finish while the permit is held, except by shedding.
	select {
	case code := <-second:
		close(release)
		t.Fatalf("the second upload finished with %d while the permit was held: it shed or was admitted concurrently instead of waiting", code)
	case <-time.After(80 * time.Millisecond):
	}
	close(release)

	if code := await(second, "the waiting upload"); code != http.StatusOK {
		t.Errorf("status = %d, want 200: the bounded wait did not absorb a brief contention", code)
	}
	if code := await(first, "the first upload"); code != http.StatusOK {
		t.Errorf("first upload status = %d, want 200", code)
	}
	if overlapped.Load() {
		t.Error("the second upload was admitted while the first held the only permit")
	}
}

// TestUploadAdmission_ProductionConstantsAdmitConcurrentUploads is the regression guard for the
// defect that flat pricing introduced: with the budget == UploadAdmissionWeightBytes,
// effective upload concurrency was exactly ONE.
//
// Every other test in this file supplies its own budget and weight, which is what kept the
// regression invisible: they proved the SEMAPHORE's arithmetic and never the arithmetic the
// service actually ships. This one wires the real production constants and the real pricing
// function, so it fails if that pair ever again admits a single upload at a time.
//
// The proof is a RENDEZVOUS, not a timing measurement. Each admitted handler decrements a
// WaitGroup and then blocks on it, so no handler can leave until all wantConcurrent have arrived
// together. If admission only ever lets one through, the barrier is never satisfied, the
// handlers never return, and the test fails by timeout rather than passing on a lucky sleep.
// There is no elapsed-time threshold anywhere in the assertion.
func TestUploadAdmission_ProductionConstantsAdmitConcurrentUploads(t *testing.T) {
	// A realistic small creative: a logo, far below the worst-case upload the weight ceiling is
	// priced for. Declared via Content-Length, which is what the pricing function reads.
	const smallUpload = 256 << 10 // 256 KiB

	// The budget exactly as production builds it (container.newUploadBudget): the fallback size
	// with the 80 MiB pixel reserve held back from the wire stage. A reserveless budget would
	// let this test admit ~25 and miss a change that shrinks the wire share production actually
	// has (#445 review).
	budget := membudget.NewWithReserve(constants.UploadMemoryBudgetFallbackBytes, constants.CreativeDecodePeakBytes)
	wantConcurrent := int(budget.FirstStageLimit() / constants.UploadAdmissionWeightFor(smallUpload))
	// 15 is the concurrency the constants promise a default pod (UploadAdmissionMinWeightBytes).
	if wantConcurrent < 15 {
		t.Fatalf("production constants price a %d-byte upload at %d against a %d wire share "+
			"(budget %d less reserve), admitting %d at a time; the default pod promises 15",
			smallUpload, constants.UploadAdmissionWeightFor(smallUpload), budget.FirstStageLimit(),
			budget.Total(), wantConcurrent)
	}

	var arrived sync.WaitGroup
	arrived.Add(wantConcurrent)
	var admitted atomic.Int64

	h := UploadAdmissionShared(
		budget,
		constants.MaxRequestBodyBytes,
		constants.UploadAdmissionWeightFor,
		constants.UploadAdmissionWait,
	)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		admitted.Add(1)
		// Announce arrival, then block until every other admitted handler has arrived. This
		// is the concurrency proof: it can only be satisfied by wantConcurrent handlers
		// being inside the middleware AT THE SAME MOMENT.
		arrived.Done()
		arrived.Wait()
		w.WriteHeader(http.StatusOK)
	}))

	done := make(chan int, wantConcurrent)
	for range wantConcurrent {
		go func() {
			req := httptest.NewRequest(http.MethodPost, testUploadPath,
				strings.NewReader(strings.Repeat("x", smallUpload)))
			req.ContentLength = smallUpload
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			done <- rec.Code
		}()
	}

	for i := range wantConcurrent {
		select {
		case code := <-done:
			if code != http.StatusOK {
				t.Errorf("request %d: status = %d, want %d; it was shed rather than admitted "+
					"alongside the others", i, code, http.StatusOK)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d of %d uploads were admitted concurrently: the rendezvous never "+
				"completed, so the budget does not admit %d at once",
				admitted.Load(), wantConcurrent, wantConcurrent)
		}
	}

	if got := admitted.Load(); got != int64(wantConcurrent) {
		t.Errorf("admitted %d uploads, want %d", got, wantConcurrent)
	}
	t.Logf("production constants admitted %d concurrent %d KiB uploads (weight %d each, wire share %d of budget %d)",
		wantConcurrent, smallUpload>>10,
		constants.UploadAdmissionWeightFor(smallUpload), budget.FirstStageLimit(), budget.Total())
}

// TestUploadAdmission_SlowBodyDoesNotPinTheWholeBudget states the availability property in the
// terms the failure actually took: a client that dribbles its body holds a permit for as long as
// the read lasts, so the question is whether that hold excludes everyone else.
//
// Under flat pricing it did — one slow upload took the entire budget and every concurrent upload
// shed with 503. The slow request here never completes during the test; a second, ordinary
// upload must still be admitted and must still return 200 while the slow one is parked inside
// the middleware holding its permit.
func TestUploadAdmission_SlowBodyDoesNotPinTheWholeBudget(t *testing.T) {
	const smallUpload = 256 << 10

	parked := make(chan struct{})
	release := make(chan struct{})
	defer close(release)

	var slow atomic.Bool
	h := UploadAdmission(
		constants.UploadMemoryBudgetFallbackBytes,
		constants.MaxRequestBodyBytes,
		constants.UploadAdmissionWeightFor,
		constants.UploadAdmissionWait,
	)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Slow") == "1" {
			slow.Store(true)
			close(parked)
			<-release // hold the permit for the rest of the test
		}
		w.WriteHeader(http.StatusOK)
	}))

	go func() {
		req := httptest.NewRequest(http.MethodPost, testUploadPath,
			strings.NewReader(strings.Repeat("x", smallUpload)))
		req.ContentLength = smallUpload
		req.Header.Set("X-Slow", "1")
		h.ServeHTTP(httptest.NewRecorder(), req)
	}()

	// Wait for the slow request to be INSIDE the handler holding its permit. No sleep: the
	// channel close is the happens-before edge.
	select {
	case <-parked:
	case <-time.After(10 * time.Second):
		t.Fatal("the slow upload was never admitted; the test proved nothing")
	}
	if !slow.Load() {
		t.Fatal("slow upload did not register as parked")
	}

	req := httptest.NewRequest(http.MethodPost, testUploadPath,
		strings.NewReader(strings.Repeat("x", smallUpload)))
	req.ContentLength = smallUpload
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("second upload status = %d, want %d: a single slow body still pins the whole "+
			"upload budget, so one client can deny the route to every other", rec.Code, http.StatusOK)
	}
}

// TestUploadAdmissionWeightFor_PricesWithoutUnderCharging binds the pricing rule's contract.
//
// The property that matters is one-directional: no input may be priced BELOW what the same
// bytes could cost, and nothing may exceed the worst-case ceiling. Each expectation is written
// as an independent claim about the input, not derived from the constant under test, so a
// mutated constant cannot make the test agree with it.
func TestUploadAdmissionWeightFor_PricesWithoutUnderCharging(t *testing.T) {
	ceiling := constants.UploadAdmissionWeightBytes
	floor := constants.UploadAdmissionMinWeightBytes

	t.Run("unknown length is charged the worst-case ceiling, not the floor", func(t *testing.T) {
		// Chunked or absent. The floor was tried here and REVERTED: the permit is taken before
		// the body is read, so the server cannot know what an undeclared body will spend, and
		// floor-pricing admitted 16 concurrent uploads each holding a ~31.5 MiB decoded slice
		// live through the whole insert -- ~480 MiB on a 512 MiB pod, pre-auth. Serializing
		// undeclared uploads is the accepted cost; issue #183 (pkg/uploadclient.RequestEncoder,
		// which makes the generated client declare its length) is what restores concurrency, by
		// making this branch rare instead of the default.
		if got := constants.UploadAdmissionWeightFor(-1); got != ceiling {
			t.Errorf("weight for unknown length = %d, want the worst-case ceiling %d", got, ceiling)
		}
		// The claim that actually matters, stated independently of the constant above: an
		// undeclared upload must be charged at least what a MAXIMUM-SIZE body would cost, or
		// N of them can be admitted together and the aggregate is unbounded.
		if got := constants.UploadAdmissionWeightFor(-1); got < constants.UploadAdmissionWeightFor(constants.MaxRequestBodyBytes) {
			t.Errorf("weight for unknown length = %d, less than a maximum-size declared body "+
				"costs (%d): an undeclared body can be exactly that large, so this under-charges",
				got, constants.UploadAdmissionWeightFor(constants.MaxRequestBodyBytes))
		}
		// And the consequence, asserted directly rather than left implicit: the budget admits
		// exactly ONE undeclared upload at a time.
		if admits := constants.UploadMemoryBudgetFallbackBytes / constants.UploadAdmissionWeightFor(-1); admits != 1 {
			t.Errorf("budget admits %d concurrent undeclared uploads, want exactly 1: the "+
				"aggregate of concurrent undeclared bodies is what this pricing bounds", admits)
		}
	})

	t.Run("a tiny body is charged the floor, never nothing", func(t *testing.T) {
		for _, n := range []int64{0, 1, 1024} {
			if got := constants.UploadAdmissionWeightFor(n); got != floor {
				t.Errorf("weight for %d bytes = %d, want the floor %d: an unfloored charge lets "+
					"unboundedly many tiny uploads share one budget", n, got, floor)
			}
		}
	})

	t.Run("a maximum-size body is charged the ceiling", func(t *testing.T) {
		if got := constants.UploadAdmissionWeightFor(constants.MaxRequestBodyBytes); got != ceiling {
			t.Errorf("weight for a max-size body = %d, want the ceiling %d", got, ceiling)
		}
	})

	t.Run("nothing is ever priced above the ceiling", func(t *testing.T) {
		// Including absurd and overflow-adjacent inputs: this multiplies a caller-supplied
		// number, so the guard must hold for values no honest client would send.
		for _, n := range []int64{
			constants.MaxRequestBodyBytes * 10,
			1 << 40,
			math.MaxInt64,
		} {
			if got := constants.UploadAdmissionWeightFor(n); got != ceiling {
				t.Errorf("weight for %d = %d, want the ceiling %d (no overflow, no wraparound)",
					n, got, ceiling)
			}
		}
	})

	t.Run("price rises with size", func(t *testing.T) {
		small := constants.UploadAdmissionWeightFor(4 << 20)
		large := constants.UploadAdmissionWeightFor(16 << 20)
		if small >= large {
			t.Errorf("weight(4 MiB)=%d weight(16 MiB)=%d: pricing is not proportional, so a "+
				"small upload is charged like a large one", small, large)
		}
	})

	t.Run("a priced request never exceeds the budget", func(t *testing.T) {
		// If any legal request priced above the budget, it could never be admitted at all.
		if ceiling > constants.UploadMemoryBudgetFallbackBytes {
			t.Errorf("ceiling %d exceeds budget %d: a maximum-size upload could never be admitted",
				ceiling, constants.UploadMemoryBudgetFallbackBytes)
		}
	})
}

// TestUploadAdmission_UndeclaredLengthUploadsSerialize pins the memory bound for the case the
// server cannot price: a body whose length is not declared.
//
// This test previously asserted the OPPOSITE -- that undeclared uploads run concurrently -- when
// unknown length was charged the 8 MiB floor. That pricing was reverted because the permit is
// taken BEFORE the body is read, so a floor charge assumes "small" about a request that may be
// worst-case: 16 admitted uploads each hold a ~31.5 MiB decoded slice live through the whole
// insert (internal/service keeps p.Bytes in asset.Bytes past sha256Hex and CreateAsset), which
// is ~480 MiB on a 512 MiB pod, reachable pre-auth. Neither other control bounds that sum --
// MaxBodyBytes caps ONE body, and the decode reservation covers only the pixel buffer and
// releases when image.Decode returns.
//
// So the property under test is now: ONE undeclared upload at a time, and the next is SHED with
// 503 rather than queued or admitted. Issue #183 (pkg/uploadclient.RequestEncoder makes the
// generated client declare its length) is what restores concurrency for ordinary uploads, by
// moving them off this branch entirely.
//
// The proof does not use sleeps or elapsed time. The first handler blocks until the test
// releases it, so while it is parked the budget is provably exhausted; a second request sent in
// that window must come back 503. The release channel is what makes the window deterministic.
func TestUploadAdmission_UndeclaredLengthUploadsSerialize(t *testing.T) {
	// ContentLength -1 is what net/http reports for a chunked or otherwise undeclared body --
	// the value the generated client produces with goa's stock encoder.
	const undeclared int64 = -1

	// Stated as an independent claim rather than derived from the constant under test: an
	// undeclared upload must take the WHOLE budget, so exactly one fits.
	if admits := constants.UploadMemoryBudgetFallbackBytes / constants.UploadAdmissionWeightFor(undeclared); admits != 1 {
		t.Fatalf("production constants admit %d concurrent undeclared uploads, want exactly 1: "+
			"the aggregate of concurrent undeclared bodies would be unbounded", admits)
	}

	parked := make(chan struct{})
	release := make(chan struct{})
	var admitted atomic.Int64

	h := UploadAdmission(
		constants.UploadMemoryBudgetFallbackBytes,
		constants.MaxRequestBodyBytes,
		constants.UploadAdmissionWeightFor,
		constants.UploadAdmissionWait,
	)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if admitted.Add(1) == 1 {
			close(parked)
			<-release
		}
		w.WriteHeader(http.StatusOK)
	}))

	first := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, testUploadPath, strings.NewReader(`{}`))
		// httptest.NewRequest infers a Content-Length from the reader, so it must be cleared
		// explicitly: the subject under test is the branch that runs when the length is
		// UNKNOWN, and leaving the inferred value would exercise the declared-size path.
		req.ContentLength = undeclared
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		first <- rec.Code
	}()

	// Wait for the first request to be INSIDE the handler holding its permit. Until this
	// fires, a 503 from the second request would prove nothing about contention.
	select {
	case <-parked:
	case <-time.After(10 * time.Second):
		t.Fatal("the first undeclared upload was never admitted")
	}

	// The budget is now provably exhausted by one request. A second must be shed.
	req := httptest.NewRequest(http.MethodPost, testUploadPath, strings.NewReader(`{}`))
	req.ContentLength = undeclared
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("second undeclared upload: status = %d, want %d -- one undeclared request must "+
			"take the whole budget, so a concurrent one is shed rather than admitted",
			rec.Code, http.StatusServiceUnavailable)
	}
	if got := admitted.Load(); got != 1 {
		t.Errorf("%d undeclared uploads entered the handler concurrently, want 1: the aggregate "+
			"wire+decoded memory of concurrent undeclared bodies is not bounded", got)
	}

	close(release)
	if code := <-first; code != http.StatusOK {
		t.Errorf("first undeclared upload: status = %d, want %d", code, http.StatusOK)
	}
}
