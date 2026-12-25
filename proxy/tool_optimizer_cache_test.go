package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sozercan/vekil/logger"
	"github.com/sozercan/vekil/models"
)

type scriptedReducer struct {
	calls  atomic.Int32
	reduce func(context.Context, ToolOutputReduceRequest) (ToolOutputReduceResult, error)
}

func (*scriptedReducer) ID() string                    { return "scripted" }
func (*scriptedReducer) optimizerUsesExternalProcess() {}

func (*scriptedReducer) RewriteCommand(context.Context, ToolCommandRewriteRequest) (ToolCommandRewriteResult, error) {
	return ToolCommandRewriteResult{}, nil
}

func (o *scriptedReducer) ReduceOutput(ctx context.Context, req ToolOutputReduceRequest) (ToolOutputReduceResult, error) {
	o.calls.Add(1)
	return o.reduce(ctx, req)
}

func shortenOutput(_ context.Context, req ToolOutputReduceRequest) (ToolOutputReduceResult, error) {
	return ToolOutputReduceResult{Changed: true, Output: "reduced " + req.CallID, Reason: "shortened"}, nil
}

func hangUntilCanceled(ctx context.Context, _ ToolOutputReduceRequest) (ToolOutputReduceResult, error) {
	<-ctx.Done()
	return ToolOutputReduceResult{}, ctx.Err()
}

func reducerHandler(providers ...ToolOptimizer) *ProxyHandler {
	staged := make([]stagedToolOptimizer, 0, len(providers))
	for _, provider := range providers {
		staged = append(staged, stagedToolOptimizer{optimizer: provider, outputReduce: true})
	}
	return &ProxyHandler{
		log: logger.NewWithWriter(logger.LevelError, io.Discard),
		toolOptimizers: NewToolOptimizerManager(ToolOptimizersConfig{
			Enabled:      true,
			OutputReduce: ToolOptimizerOutputConfig{Enabled: true, TimeoutMS: 500, MinInputBytes: 20},
		}, staged),
		toolContexts: NewToolExecutionContextStore(),
	}
}

func rawToolOutput(turn int) string { return strings.Repeat(fmt.Sprintf("line %d ok\n", turn), 10) }

type reductionSurface struct {
	name    string
	history func(testing.TB, int) []byte
	rewrite func(testing.TB, *ProxyHandler, context.Context, []byte) []json.RawMessage
}

func chatReductionHistory(tb testing.TB, turns int) []byte {
	messages := []any{map[string]any{"role": "user", "content": "go"}}
	for turn := range turns {
		id := fmt.Sprintf("call-%d", turn)
		messages = append(messages,
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
				"id": id, "type": "function",
				"function": map[string]any{"name": "shell_command", "arguments": fmt.Sprintf(`{"command":"make step%d"}`, turn)},
			}}},
			map[string]any{"role": "tool", "tool_call_id": id, "content": rawToolOutput(turn)})
	}
	return mustMarshalReductionJSON(tb, map[string]any{"model": "gpt-test", "messages": messages})
}

func responsesReductionHistory(tb testing.TB, turns int) []byte {
	items := []any{}
	for turn := range turns {
		id := fmt.Sprintf("call-%d", turn)
		items = append(items,
			map[string]any{"type": "function_call", "name": "shell_command", "call_id": id, "arguments": fmt.Sprintf(`{"command":"make step%d"}`, turn)},
			map[string]any{"type": "function_call_output", "call_id": id, "output": rawToolOutput(turn)})
	}
	return mustMarshalReductionJSON(tb, map[string]any{"model": "gpt-test", "input": items})
}

func mustMarshalReductionJSON(tb testing.TB, value any) []byte {
	tb.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		tb.Fatal(err)
	}
	return body
}

func rawReductionItems(tb testing.TB, body []byte, field string) []json.RawMessage {
	tb.Helper()
	var payload map[string]json.RawMessage
	var items []json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		tb.Fatal(err)
	}
	if err := json.Unmarshal(payload[field], &items); err != nil {
		tb.Fatal(err)
	}
	return items
}

var reductionSurfaces = []reductionSurface{
	{name: "responses", history: responsesReductionHistory, rewrite: func(tb testing.TB, h *ProxyHandler, ctx context.Context, body []byte) []json.RawMessage {
		rewritten, _ := h.maybeReduceResponsesToolOutputsInRequestBody(ctx, body, h.toolContexts, "session:s")
		return rawReductionItems(tb, rewritten, "input")
	}},
	{name: "chat", history: chatReductionHistory, rewrite: func(tb testing.TB, h *ProxyHandler, ctx context.Context, body []byte) []json.RawMessage {
		return rawReductionItems(tb, h.rewriteOpenAIChatRequestBodyWithToolOptimizers(ctx, body, h.toolContexts, "session:s"), "messages")
	}},
	{name: "translated", history: chatReductionHistory, rewrite: func(tb testing.TB, h *ProxyHandler, ctx context.Context, body []byte) []json.RawMessage {
		var req models.OpenAIRequest
		if err := json.Unmarshal(body, &req); err != nil {
			tb.Fatal(err)
		}
		h.maybeReduceOpenAIChatToolOutputs(ctx, &req, h.toolContexts, "session:s")
		return rawReductionItems(tb, mustMarshalReductionJSON(tb, req), "messages")
	}},
}

func countUnreduced(items []json.RawMessage) int {
	count := 0
	for _, item := range items {
		if bytes.Contains(item, []byte(" ok")) {
			count++
		}
	}
	return count
}

func countReduced(items []json.RawMessage) int {
	count := 0
	for _, item := range items {
		if bytes.Contains(item, []byte("reduced call-")) {
			count++
		}
	}
	return count
}

func TestToolOutputReductionRunsOncePerOutputAcrossTurns(t *testing.T) {
	const turns = 30
	for _, surface := range reductionSurfaces {
		t.Run(surface.name, func(t *testing.T) {
			reducer := &scriptedReducer{reduce: shortenOutput}
			h := reducerHandler(reducer)
			var previous []json.RawMessage
			for turn := 1; turn <= turns; turn++ {
				items := surface.rewrite(t, h, context.Background(), surface.history(t, turn))
				if calls := int(reducer.calls.Load()); calls != turn {
					t.Fatalf("turn %d: optimizer calls = %d, want one per distinct output", turn, calls)
				}
				if unreduced := countUnreduced(items); unreduced != 0 {
					t.Fatalf("turn %d: %d outputs were not reduced", turn, unreduced)
				}
				for i := range previous {
					if !bytes.Equal(previous[i], items[i]) {
						t.Fatalf("turn %d changed history item %d:\n%s\n%s", turn, i, previous[i], items[i])
					}
				}
				previous = items
			}
		})
	}
}

func TestToolOutputReductionReachesOutputsPastTheTurnLimit(t *testing.T) {
	for _, surface := range reductionSurfaces {
		t.Run(surface.name, func(t *testing.T) {
			reducer := &scriptedReducer{reduce: shortenOutput}
			h := reducerHandler(reducer)
			body := surface.history(t, 20)
			for turn, want := range []int{8, 16, 20, 20} {
				items := surface.rewrite(t, h, context.Background(), body)
				if calls, reduced := int(reducer.calls.Load()), countReduced(items); calls != want || reduced != want {
					t.Fatalf("turn %d: calls = %d, reduced = %d, want %d", turn+1, calls, reduced, want)
				}
			}
		})
	}
}

func TestToolOutputReductionRemembersUnchangedOutputs(t *testing.T) {
	for _, surface := range reductionSurfaces {
		t.Run(surface.name, func(t *testing.T) {
			reducer := &scriptedReducer{reduce: func(_ context.Context, req ToolOutputReduceRequest) (ToolOutputReduceResult, error) {
				return ToolOutputReduceResult{Changed: true, Output: req.Output}, nil
			}}
			h := reducerHandler(reducer)
			for range 3 {
				if items := surface.rewrite(t, h, context.Background(), surface.history(t, 5)); countUnreduced(items) != 5 {
					t.Fatal("unchanged outputs were modified")
				}
			}
			if calls := reducer.calls.Load(); calls != 5 {
				t.Fatalf("optimizer calls = %d, want 5", calls)
			}
		})
	}
}

func TestToolOutputReductionRetriesFailuresAfterDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		surface := reductionSurfaces[0]
		reducer := &scriptedReducer{reduce: func(context.Context, ToolOutputReduceRequest) (ToolOutputReduceResult, error) {
			return ToolOutputReduceResult{}, errors.New("exit status 2")
		}}
		h := reducerHandler(reducer)
		body := surface.history(t, 3)
		for range 10 {
			if items := surface.rewrite(t, h, context.Background(), body); countUnreduced(items) != 3 {
				t.Fatal("failed optimizer modified outputs")
			}
			time.Sleep(time.Second)
		}
		if calls := reducer.calls.Load(); calls != 3 {
			t.Fatalf("failed optimizer calls = %d, want one per output before the retry delay", calls)
		}
		reducer.reduce = shortenOutput
		time.Sleep(toolOutputReductionRetryDelay)
		if items := surface.rewrite(t, h, context.Background(), body); countReduced(items) != 3 {
			t.Fatal("outputs stayed unreduced after the optimizer recovered")
		}
	})
}

func TestToolOutputReductionKeepsFallbackResultAfterFailure(t *testing.T) {
	preferred := &scriptedReducer{reduce: func(context.Context, ToolOutputReduceRequest) (ToolOutputReduceResult, error) {
		return ToolOutputReduceResult{}, errors.New("exit status 2")
	}}
	h := reducerHandler(preferred, &scriptedReducer{reduce: shortenOutput})
	surface := reductionSurfaces[0]
	first := surface.rewrite(t, h, context.Background(), surface.history(t, 1))
	preferred.reduce = func(context.Context, ToolOutputReduceRequest) (ToolOutputReduceResult, error) {
		return ToolOutputReduceResult{Changed: true, Output: "different"}, nil
	}
	second := surface.rewrite(t, h, context.Background(), surface.history(t, 1))
	if countReduced(first) != 1 || !bytes.Equal(first[1], second[1]) {
		t.Fatalf("history changed after the preferred provider recovered:\n%s\n%s", first[1], second[1])
	}
}

func TestToolOutputReductionHangCostsOneTimeoutPerPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		surface := reductionSurfaces[0]
		reducer := &scriptedReducer{reduce: hangUntilCanceled}
		h := reducerHandler(reducer)
		var waited time.Duration
		for turn := 1; turn <= 25; turn++ {
			body := surface.history(t, turn)
			started := time.Now()
			if items := surface.rewrite(t, h, context.Background(), body); countUnreduced(items) != turn {
				t.Fatal("hung optimizer modified outputs")
			}
			waited += time.Since(started)
			time.Sleep(time.Second)
		}
		if calls := reducer.calls.Load(); calls != 1 || waited != 500*time.Millisecond {
			t.Fatalf("hung optimizer cost %v over %d calls, want one 500ms timeout", waited, calls)
		}
		reducer.reduce = shortenOutput
		time.Sleep(toolOutputReductionRetryDelay)
		for range 4 {
			surface.rewrite(t, h, context.Background(), surface.history(t, 25))
		}
		if items := surface.rewrite(t, h, context.Background(), surface.history(t, 25)); countReduced(items) != 25 {
			t.Fatalf("reduced %d of 25 outputs after the optimizer recovered", countReduced(items))
		}
	})
}

func TestToolOutputReductionHangOnOneOutputDoesNotBlockOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		surface := reductionSurfaces[0]
		reducer := &scriptedReducer{reduce: func(ctx context.Context, req ToolOutputReduceRequest) (ToolOutputReduceResult, error) {
			if req.CallID == "call-1" {
				return hangUntilCanceled(ctx, req)
			}
			return shortenOutput(ctx, req)
		}}
		h := reducerHandler(reducer)
		body := surface.history(t, 5)
		for turn, wantCalls := range []int32{2, 3, 3} {
			items := surface.rewrite(t, h, context.Background(), body)
			if calls := reducer.calls.Load(); countReduced(items) != 1 || calls != wantCalls {
				t.Fatalf("turn %d: reduced %d outputs with %d calls, want 1 with %d", turn+1, countReduced(items), calls, wantCalls)
			}
		}
		time.Sleep(toolOutputReductionStallPause)
		if items := surface.rewrite(t, h, context.Background(), body); countReduced(items) != 4 {
			t.Fatalf("reduced %d outputs after the pause, want every output except the hanging one", countReduced(items))
		}
	})
}

func TestToolOutputReductionDoesNotRecordInterruptedCalls(t *testing.T) {
	t.Run("client canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		reducer := &scriptedReducer{reduce: func(ctx context.Context, req ToolOutputReduceRequest) (ToolOutputReduceResult, error) {
			cancel()
			return hangUntilCanceled(ctx, req)
		}}
		h := reducerHandler(reducer)
		req := ToolOutputReduceRequest{CallID: "call-0", Output: rawToolOutput(0)}
		if result := h.toolOptimizers.ReduceOutput(ctx, req); result.Changed {
			t.Fatalf("canceled call changed output: %+v", result)
		}
		reducer.reduce = shortenOutput
		if result := h.toolOptimizers.ReduceOutput(context.Background(), req); !result.Changed {
			t.Fatal("canceled call was remembered as a failure")
		}
	})
	t.Run("request deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reducer := &scriptedReducer{reduce: hangUntilCanceled}
			h := reducerHandler(reducer)
			surface := reductionSurfaces[0]
			ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
			defer cancel()
			surface.rewrite(t, h, ctx, surface.history(t, 1))
			reducer.reduce = shortenOutput
			if reduced := countReduced(surface.rewrite(t, h, context.Background(), surface.history(t, 1))); reduced != 1 {
				t.Fatal("request deadline was remembered as an optimizer hang")
			}
		})
	})
	t.Run("waiting for a process slot", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			second := &scriptedReducer{reduce: hangUntilCanceled}
			h := reducerHandler(noopToolOptimizer{}, second)
			for range cap(h.toolOptimizers.externalCalls) {
				h.toolOptimizers.externalCalls <- struct{}{}
			}
			go func() {
				time.Sleep(400 * time.Millisecond)
				for range cap(h.toolOptimizers.externalCalls) {
					<-h.toolOptimizers.externalCalls
				}
			}()
			surface := reductionSurfaces[0]
			surface.rewrite(t, h, context.Background(), surface.history(t, 1))
			second.reduce = shortenOutput
			if reduced := countReduced(surface.rewrite(t, h, context.Background(), surface.history(t, 1))); reduced != 1 {
				t.Fatal("waiting for a process slot was remembered as an optimizer hang")
			}
		})
	})
	t.Run("leftover budget", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			durations := map[string]time.Duration{"call-0": 100 * time.Millisecond, "call-1": 425 * time.Millisecond, "call-2": 425 * time.Millisecond}
			reducer := &scriptedReducer{reduce: func(ctx context.Context, req ToolOutputReduceRequest) (ToolOutputReduceResult, error) {
				select {
				case <-time.After(durations[req.CallID]):
					return shortenOutput(ctx, req)
				case <-ctx.Done():
					return ToolOutputReduceResult{}, ctx.Err()
				}
			}}
			h := reducerHandler(reducer)
			surface := reductionSurfaces[0]
			for turn, want := range []int{1, 2, 3} {
				if reduced := countReduced(surface.rewrite(t, h, context.Background(), surface.history(t, 3))); reduced != want {
					t.Fatalf("turn %d reduced %d outputs, want %d", turn+1, reduced, want)
				}
			}
		})
	})
	t.Run("later provider not reached", func(t *testing.T) {
		unchanged := &scriptedReducer{reduce: func(context.Context, ToolOutputReduceRequest) (ToolOutputReduceResult, error) {
			return ToolOutputReduceResult{}, nil
		}}
		second := &scriptedReducer{reduce: func(ctx context.Context, req ToolOutputReduceRequest) (ToolOutputReduceResult, error) {
			if req.CallID == "call-0" {
				return ToolOutputReduceResult{}, nil
			}
			return shortenOutput(ctx, req)
		}}
		third := &scriptedReducer{reduce: shortenOutput}
		h := reducerHandler(unchanged, second, third)
		surface := reductionSurfaces[0]
		for turn, want := range []int{3, 4} {
			if reduced := countReduced(surface.rewrite(t, h, context.Background(), surface.history(t, 4))); reduced != want {
				t.Fatalf("turn %d reduced %d outputs, want %d", turn+1, reduced, want)
			}
		}
	})
}

func TestToolOutputReductionKeyCoversEveryOptimizerInput(t *testing.T) {
	base := ToolOutputReduceRequest{
		ToolName: "shell", CallID: "call", Command: "go test", FilterHint: "go-test", Output: "out",
		Metadata: map[string]string{"a": "1", "b": "2"},
	}
	variants := map[string]func(*ToolOutputReduceRequest){
		"tool name":      func(r *ToolOutputReduceRequest) { r.ToolName = "bash" },
		"call id":        func(r *ToolOutputReduceRequest) { r.CallID = "other" },
		"command":        func(r *ToolOutputReduceRequest) { r.Command = "go vet" },
		"filter hint":    func(r *ToolOutputReduceRequest) { r.FilterHint = "" },
		"output":         func(r *ToolOutputReduceRequest) { r.Output = "ouT" },
		"metadata value": func(r *ToolOutputReduceRequest) { r.Metadata = map[string]string{"a": "1", "b": "3"} },
		"metadata name":  func(r *ToolOutputReduceRequest) { r.Metadata = map[string]string{"a": "1", "c": "2"} },
		"field boundary": func(r *ToolOutputReduceRequest) { r.ToolName, r.CallID = "shellc", "all" },
	}
	key := newToolOutputReductionKey(base)
	same := base
	same.Metadata = map[string]string{"b": "2", "a": "1"}
	if newToolOutputReductionKey(same) != key {
		t.Fatal("equal requests have different keys")
	}
	for name, change := range variants {
		changed := base
		change(&changed)
		if newToolOutputReductionKey(changed) == key {
			t.Errorf("%s does not affect the key", name)
		}
	}
}

func TestToolOutputReductionSharesConcurrentCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reducer := &scriptedReducer{reduce: func(ctx context.Context, req ToolOutputReduceRequest) (ToolOutputReduceResult, error) {
			time.Sleep(20 * time.Millisecond)
			return shortenOutput(ctx, req)
		}}
		h := reducerHandler(reducer)
		surface := reductionSurfaces[0]
		body := surface.history(t, 5)
		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() {
				if items := surface.rewrite(t, h, context.Background(), body); countReduced(items) != 5 {
					t.Errorf("reduced %d outputs, want 5", countReduced(items))
				}
			})
		}
		wg.Wait()
		if calls := reducer.calls.Load(); calls != 5 {
			t.Fatalf("optimizer calls = %d, want one per distinct output", calls)
		}
	})
}

func TestToolOutputReductionWaiterTakesOverCanceledCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reducer := &scriptedReducer{}
		reducer.reduce = func(ctx context.Context, req ToolOutputReduceRequest) (ToolOutputReduceResult, error) {
			if reducer.calls.Load() == 1 {
				return hangUntilCanceled(ctx, req)
			}
			return shortenOutput(ctx, req)
		}
		manager := reducerHandler(reducer).toolOptimizers
		req := ToolOutputReduceRequest{CallID: "call-0", Output: rawToolOutput(0)}
		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		go manager.ReduceOutput(leaderCtx, req)
		synctest.Wait()
		waiter := make(chan ToolOutputReduceResult, 1)
		go func() { waiter <- manager.ReduceOutput(context.Background(), req) }()
		synctest.Wait()
		cancelLeader()
		if result := <-waiter; !result.Changed || reducer.calls.Load() != 2 {
			t.Fatalf("waiter result = %+v after %d calls", result, reducer.calls.Load())
		}
	})
}

func TestToolOutputReductionCacheIsBounded(t *testing.T) {
	const replacementBytes = 1 << 20
	reducer := &scriptedReducer{reduce: func(context.Context, ToolOutputReduceRequest) (ToolOutputReduceResult, error) {
		return ToolOutputReduceResult{Changed: true, Output: strings.Repeat("r", replacementBytes), Reason: strings.Repeat("why", 1000)}, nil
	}}
	manager := reducerHandler(reducer).toolOptimizers
	reduce := func(call int) {
		manager.ReduceOutput(context.Background(), ToolOutputReduceRequest{CallID: fmt.Sprint(call), Output: rawToolOutput(call)})
	}
	for call := range 40 {
		reduce(call)
		reduce(0)
	}
	cache := &manager.reductions
	want := maxToolOutputReductionCacheBytes / (replacementBytes + toolOutputReductionCacheEntryBytes)
	if len(cache.entries) != want || cache.order.Len() != want || len(cache.running) != 0 {
		t.Fatalf("entries = %d, order = %d, running = %d, want %d entries", len(cache.entries), cache.order.Len(), len(cache.running), want)
	}
	retained := 0
	for element := cache.order.Front(); element != nil; element = element.Next() {
		entry := element.Value.(*toolOutputReductionEntry)
		if entry.result.Reason != "" {
			t.Fatal("cache retained the optimizer reason")
		}
		retained += entry.cost()
	}
	if retained != cache.bytes || retained > maxToolOutputReductionCacheBytes {
		t.Fatalf("retained %d bytes, accounted %d", retained, cache.bytes)
	}
	if calls := reducer.calls.Load(); calls != 40 {
		t.Fatalf("optimizer calls = %d, want 40 with the reused entry kept", calls)
	}
}

func BenchmarkToolOutputReductionConversation(b *testing.B) {
	for _, turns := range []int{25, 50, 100} {
		b.Run(fmt.Sprintf("turns=%d", turns), func(b *testing.B) {
			bodies := make([][]byte, turns)
			for turn := range bodies {
				bodies[turn] = responsesReductionHistory(b, turn+1)
			}
			reducer := &scriptedReducer{reduce: shortenOutput}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				h := reducerHandler(reducer)
				for _, body := range bodies {
					h.maybeReduceResponsesToolOutputsInRequestBody(context.Background(), body, h.toolContexts, "session:s")
				}
			}
			b.ReportMetric(float64(reducer.calls.Load())/float64(b.N), "optimizer-calls/op")
		})
	}
}
