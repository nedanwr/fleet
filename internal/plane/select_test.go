package plane

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/store"
)

// doneCounter counts how often the store checks the context, a stand-in for
// how many times the node list is loaded.
type doneCounter struct {
	context.Context
	n *atomic.Int32
}

func (c doneCounter) Done() <-chan struct{} { c.n.Add(1); return c.Context.Done() }

func TestSelectNodesLoadsOnce(t *testing.T) {
	ctx := WithVia(context.Background(), "local")
	p, st := newTestPlane(t, Config{})
	// The startup rollup shares the store's one connection; waiting for it
	// would add a context check.
	p.stopMetrics()
	<-p.metricsDone
	now := time.Now()
	for _, h := range []string{"web-1", "web-2", "db"} {
		k, _ := keys.Generate()
		if err := st.AddToken(ctx, []byte(h), now, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		n := store.Node{ID: "id-" + h, PublicKey: keys.Public(k), TailscaleID: "ts-" + h, Hostname: h, PairedAt: now}
		if err := st.PairNode(ctx, []byte(h), n, now); err != nil {
			t.Fatal(err)
		}
	}
	sel := func(refs ...string) ([]*target, int32, error) {
		var n atomic.Int32
		ts, err := p.selectNodes(doneCounter{ctx, &n}, refs)
		return ts, n.Load(), err
	}
	_, one, err := sel("db")
	if err != nil || one == 0 {
		t.Fatalf("baseline: %d context checks, %v", one, err)
	}
	ts, many, err := sel("DB", "id-web-2", "web-1", "db")
	if err != nil || len(ts) != 3 || ts[0].Hostname != "db" || ts[1].Hostname != "web-2" || ts[2].Hostname != "web-1" {
		t.Fatalf("selected %v, %v", ts, err)
	}
	if many != one {
		t.Errorf("four names checked the context %d times, one name %d: the nodes were reloaded per name", many, one)
	}
	if _, _, err := sel("web"); err == nil || !strings.Contains(err.Error(), "several") {
		t.Errorf("ambiguous prefix: %v", err)
	}
}
