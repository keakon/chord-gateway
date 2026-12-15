package gateway

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

type identifyCaptureTransport struct {
	messages []*Message
	writes   []Message
}

func (t *identifyCaptureTransport) ReceiveMessage() (*Message, error) {
	if len(t.messages) == 0 {
		return nil, io.EOF
	}
	message := t.messages[0]
	t.messages = t.messages[1:]
	return message, nil
}

func (t *identifyCaptureTransport) WriteMessage(message Message) error {
	t.writes = append(t.writes, message)
	return nil
}

func (*identifyCaptureTransport) Close() error { return nil }

func TestIdentifyUsesFixedSingleShard(t *testing.T) {
	cfg := defaultConfig()
	cfg.apply(nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	transport := &identifyCaptureTransport{messages: []*Message{
		{Op: OpcodeHello, D: MessageDataHello{HeartbeatInterval: 60_000}},
		{Op: OpcodeDispatch, T: EventTypeReady, S: 1, D: EventReady{SessionID: "test-session"}},
	}}
	g := &gatewayImpl{
		config:       cfg,
		token:        "test-token",
		ctx:          ctx,
		cancel:       cancel,
		stateChanged: make(chan struct{}),
		writeGate:    make(chan struct{}, 1),
		generation:   1,
		active:       true,
		conn:         transport,
		connCtx:      ctx,
	}
	var result connectionResult
	g.listen(ctx, transport, 1, make(chan time.Duration, 1), func(r connectionResult) {
		result = r
	})
	if !errors.Is(result.err, io.EOF) {
		t.Fatalf("listen result = %v, want EOF", result.err)
	}
	if len(transport.writes) != 1 {
		t.Fatalf("gateway writes = %d, want one Identify", len(transport.writes))
	}
	identify, ok := transport.writes[0].D.(MessageDataIdentify)
	if !ok {
		t.Fatalf("gateway command = %T, want MessageDataIdentify", transport.writes[0].D)
	}
	if identify.Shard == nil || *identify.Shard != [2]int{0, 1} {
		t.Fatalf("Identify shard = %v, want [0 1]", identify.Shard)
	}
}
