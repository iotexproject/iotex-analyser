package server

import (
	"context"
	"errors"
	"testing"

	"github.com/iotexproject/iotex-analyser/plugin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type namedPlugin struct{ plugin.Adapter }

func (namedPlugin) Name() string { return "p177" }

type heightCalls struct{ get, reconcile, publish []string }

func stubHeights(t *testing.T, cached, committed uint64, publishErr error) *heightCalls {
	c := &heightCalls{}
	g, rc, p := getIndexHeight, reconcileIndexHeight, publishIndexHeight
	getIndexHeight = func(n string) (uint64, error) { c.get = append(c.get, n); return cached, nil }
	reconcileIndexHeight = func(n string) (uint64, error) { c.reconcile = append(c.reconcile, n); return committed, nil }
	publishIndexHeight = func(n string) (uint64, error) { c.publish = append(c.publish, n); return committed, publishErr }
	t.Cleanup(func() { getIndexHeight, reconcileIndexHeight, publishIndexHeight = g, rc, p })
	return c
}

func newTestRunner() *runner {
	return &runner{plugin: namedPlugin{}, logger: zap.NewNop(), needReconcile: true}
}

// A new runner reconciles once, then reads the cache (#177).
func TestNextHeightReconcilesFirst(t *testing.T) {
	c := stubHeights(t, 40, 41, nil)
	r := newTestRunner()
	h, err := r.nextHeight()
	require.NoError(t, err)
	require.EqualValues(t, 42, h)
	h, err = r.nextHeight()
	require.NoError(t, err)
	require.EqualValues(t, 41, h)
	require.Equal(t, []string{"p177"}, c.reconcile)
	require.Equal(t, []string{"p177"}, c.get)
}

// After a failed put the next block comes from the reconciled height.
func TestNextHeightReconcilesAfterFailedPut(t *testing.T) {
	c := stubHeights(t, 40, 41, nil)
	r := newTestRunner()
	r.needReconcile = false
	r.putFailed()
	h, err := r.nextHeight()
	require.NoError(t, err)
	require.EqualValues(t, 42, h)
	require.Len(t, c.reconcile, 1)
	require.Empty(t, c.get)
}

// A successful put publishes the committed height; if that read fails, the runner
// stops the pass and reconciles before the next block.
func TestPutDonePublishesHeight(t *testing.T) {
	c := stubHeights(t, 40, 41, nil)
	r := newTestRunner()
	r.needReconcile = false
	require.False(t, r.putDone())
	require.Equal(t, []string{"p177"}, c.publish)
	require.False(t, r.needReconcile)

	stubHeights(t, 40, 41, errors.New("db down"))
	require.True(t, r.putDone())
	require.True(t, r.needReconcile)
}

type startProbe struct {
	namedPlugin
	calls *[]string
}

func (startProbe) Type() plugin.Type { return plugin.TypeStandard }

func (p startProbe) Start(context.Context) error {
	*p.calls = append(*p.calls, "plugin.Start")
	return errors.New("stop here")
}

// The runner reconciles the cached height before the plugin's Start reads it.
func TestStartReconcilesBeforePluginStart(t *testing.T) {
	var calls []string
	c := stubHeights(t, 40, 41, nil)
	reconcileIndexHeight = func(n string) (uint64, error) {
		c.reconcile = append(c.reconcile, n)
		calls = append(calls, "reconcile")
		return 41, nil
	}
	r := &runner{plugin: startProbe{calls: &calls}, logger: zap.NewNop(), needReconcile: true}
	require.Error(t, r.Start(context.Background()))
	require.Equal(t, []string{"reconcile", "plugin.Start"}, calls)
	require.False(t, r.needReconcile)
}
