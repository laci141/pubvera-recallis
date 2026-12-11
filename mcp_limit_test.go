package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// T12: MCP calls take one of their own, fewer slots before a shared CLI slot,
// so a burst of MCP calls cannot take every slot from the web page. With
// every MCP slot held, the next MCP call fails as busy without touching the
// shared slots, and a web /api/check still runs.
func TestMCPHasItsOwnSmallerShareOfSlots(t *testing.T) {
	if mcpCLISlots != 2 {
		t.Fatalf("mcpCLISlots = %d, want 2", mcpCLISlots)
	}
	if mcpCLISlots >= defaultCLISlots {
		t.Fatalf("mcpCLISlots=%d leaves the page no slot of its own (defaultCLISlots=%d)", mcpCLISlots, defaultCLISlots)
	}
	if got := mcpSem.capacity(); got != mcpCLISlots {
		t.Fatalf("mcpSem capacity %d, want %d", got, mcpCLISlots)
	}
	if mcpSem == cliSem {
		t.Fatal("mcpSem is the shared CLI semaphore")
	}
	old := cliSlotWait
	cliSlotWait = 50 * time.Millisecond
	t.Cleanup(func() { cliSlotWait = old })

	for i := 0; i < mcpCLISlots; i++ {
		if err := mcpSem.acquire(context.Background()); err != nil {
			t.Fatalf("hold MCP slot %d: %v", i, err)
		}
		t.Cleanup(mcpSem.release)
	}
	useMCPHelper(t, "echo-args")
	runs := useMCPCounter(t)
	cs := connectMCP(t)
	text, isErr := callTool(t, cs, "check_drug_recalls", map[string]any{"drug": "aspirin"})
	if !isErr || !strings.Contains(text, "server busy, retry shortly") {
		t.Fatalf("with every MCP slot held: isError=%v text=%q, want \"server busy, retry shortly\"", isErr, text)
	}
	if n := cliSem.inUse(); n != 0 {
		t.Errorf("a refused MCP call holds %d shared CLI slots, want 0", n)
	}
	if n := runs(); n != 0 {
		t.Errorf("a refused MCP call started %d CLI process(es), want 0", n)
	}

	code, body, _ := postCheck(t, "aspirin")
	if code != http.StatusOK {
		t.Fatalf("web /api/check with both MCP slots held: status %d body %q, want 200", code, body)
	}
	if n := runs(); n != 1 {
		t.Errorf("web /api/check started %d CLI process(es), want 1", n)
	}
}
