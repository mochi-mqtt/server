// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2027 mochi-mqtt contributors

package mqtt

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"
)

type qosDropCounterHook struct {
	HookBase
	dropped atomic.Int32
}

func (h *qosDropCounterHook) ID() string { return "qos-drop-counter" }
func (h *qosDropCounterHook) Provides(b byte) bool {
	return b == OnQosDropped || b == OnConnectAuthenticate || b == OnACLCheck
}
func (h *qosDropCounterHook) OnConnectAuthenticate(cl *Client, pk packets.Packet) bool { return true }
func (h *qosDropCounterHook) OnACLCheck(cl *Client, topic string, write bool) bool     { return true }
func (h *qosDropCounterHook) OnQosDropped(cl *Client, pk packets.Packet) {
	h.dropped.Add(1)
}

type onPublishRejectHook struct {
	HookBase
	err error
}

func (h *onPublishRejectHook) ID() string { return "on-publish-reject" }
func (h *onPublishRejectHook) Provides(b byte) bool {
	return b == OnPublish || b == OnConnectAuthenticate || b == OnACLCheck
}
func (h *onPublishRejectHook) OnConnectAuthenticate(cl *Client, pk packets.Packet) bool { return true }
func (h *onPublishRejectHook) OnACLCheck(cl *Client, topic string, write bool) bool     { return true }
func (h *onPublishRejectHook) OnPublish(cl *Client, pk packets.Packet) (packets.Packet, error) {
	return pk, h.err
}

type topicRewriteEncodeHook struct {
	HookBase
	newTopic string
}

func wave2ReadPkt(r *bufio.Reader, protoVer byte) (packets.Packet, error) {
	b, err := r.ReadByte()
	if err != nil {
		return packets.Packet{}, err
	}
	var fh packets.FixedHeader
	if err := fh.Decode(b); err != nil {
		return packets.Packet{}, err
	}
	rem, _, err := packets.DecodeLength(r)
	if err != nil {
		return packets.Packet{}, err
	}
	fh.Remaining = rem
	raw := make([]byte, rem)
	if _, err := io.ReadFull(r, raw); err != nil {
		return packets.Packet{}, err
	}
	pk := packets.Packet{FixedHeader: fh, ProtocolVersion: protoVer}
	switch fh.Type {
	case packets.Connack:
		err = pk.ConnackDecode(raw)
	case packets.Publish:
		err = pk.PublishDecode(raw)
	case packets.Puback:
		err = pk.PubackDecode(raw)
	case packets.Pubrec:
		err = pk.PubrecDecode(raw)
	case packets.Pubrel:
		err = pk.PubrelDecode(raw)
	case packets.Pubcomp:
		err = pk.PubcompDecode(raw)
	case packets.Suback:
		err = pk.SubackDecode(raw)
	case packets.Disconnect:
		err = pk.DisconnectDecode(raw)
	}
	return pk, err
}

func wave2WritePkt(w io.Writer, pk packets.Packet) error {
	var buf bytes.Buffer
	var err error
	switch pk.FixedHeader.Type {
	case packets.Connect:
		err = pk.ConnectEncode(&buf)
	case packets.Publish:
		err = pk.PublishEncode(&buf)
	case packets.Puback:
		err = pk.PubackEncode(&buf)
	case packets.Disconnect:
		err = pk.DisconnectEncode(&buf)
	}
	if err != nil {
		return err
	}
	_, err = w.Write(buf.Bytes())
	return err
}

func (h *topicRewriteEncodeHook) ID() string { return "topic-rewrite-encode" }
func (h *topicRewriteEncodeHook) Provides(b byte) bool {
	return b == OnPacketEncode || b == OnConnectAuthenticate || b == OnACLCheck
}
func (h *topicRewriteEncodeHook) OnConnectAuthenticate(cl *Client, pk packets.Packet) bool {
	return true
}
func (h *topicRewriteEncodeHook) OnACLCheck(cl *Client, topic string, write bool) bool { return true }
func (h *topicRewriteEncodeHook) OnPacketEncode(cl *Client, pk packets.Packet) packets.Packet {
	if pk.FixedHeader.Type == packets.Publish && pk.TopicName != "" {
		pk.TopicName = h.newTopic
	}
	return pk
}

// Issue #558: Persistent session takeover must NOT call OnQosDropped or decrement s.Info.Inflight.
func TestSessionTakeoverPreservesStoredInflights558(t *testing.T) {
	s := New(&Options{Logger: logger})
	hook := &qosDropCounterHook{}
	require.NoError(t, s.AddHook(hook, nil))

	existing := s.NewClient(nil, "t1", "persist-558", false)
	existing.Properties.ProtocolVersion = 5
	existing.Properties.Clean = false
	existing.State.Inflight.Set(packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		PacketID:    1,
		TopicName:   "sensor/1",
		Payload:     []byte("hello"),
		Created:     time.Now().Unix(),
	})
	atomic.StoreInt64(&s.Info.Inflight, 1)
	s.Clients.Add(existing)

	cl := s.NewClient(nil, "t1", "persist-558", false)
	cl.Properties.ProtocolVersion = 5
	cl.Properties.Clean = false
	cl.Properties.Props.ReceiveMaximum = 10

	present := s.inheritClientSession(packets.Packet{
		Connect: packets.ConnectParams{ClientIdentifier: "persist-558", Clean: false},
	}, cl)
	require.True(t, present)
	require.Equal(t, int32(0), hook.dropped.Load(), "takeover must not fire OnQosDropped for transferred inflights")
	require.Equal(t, int64(1), atomic.LoadInt64(&s.Info.Inflight), "takeover must preserve s.Info.Inflight count")
	require.Equal(t, 1, cl.State.Inflight.Len())
	require.Equal(t, 0, existing.State.Inflight.Len())
}

// Issue #560: Session takeover must account for cloned unacknowledged outbound messages in sendQuota
// and park excess messages when ReceiveMaximum is smaller, preserving DUP=1 on redelivery.
func TestSessionTakeoverEnforcesSendQuota560(t *testing.T) {
	s := newServer()

	existing, _, _ := newTestClient()
	existing.ID = "quota-560"
	existing.Properties.ProtocolVersion = 5
	existing.Properties.Clean = false
	existing.Net.Conn = nil
	now := time.Now().Unix()
	for i := uint16(1); i <= 4; i++ {
		existing.State.Inflight.Set(packets.Packet{
			FixedHeader:     packets.FixedHeader{Type: packets.Publish, Qos: 1},
			ProtocolVersion: 5,
			PacketID:        i,
			TopicName:       "q/test",
			Payload:         []byte(fmt.Sprintf("msg-%d", i)),
			Properties:      packets.Properties{MessageExpiryInterval: 60},
			Created:         now - 5 + int64(i),
			Expiry:          now + 55 + int64(i),
		})
	}
	atomic.StoreInt64(&s.Info.Inflight, 4)
	s.Clients.Add(existing)

	cl, r, w := newTestClient()
	cl.ID = "quota-560"
	cl.Properties.ProtocolVersion = 5
	cl.Properties.Clean = false
	cl.Properties.Props.ReceiveMaximum = 2
	cl.State.Inflight.ResetSendQuota(2)
	cl.State.Inflight.ResetReceiveQuota(10)

	present := s.inheritClientSession(packets.Packet{
		Connect: packets.ConnectParams{ClientIdentifier: "quota-560", Clean: false},
	}, cl)
	require.True(t, present)
	require.Equal(t, int32(0), atomic.LoadInt32(&cl.State.Inflight.sendQuota), "2 active cloned messages must consume full ReceiveMaximum=2 quota")

	s.Clients.Add(cl)

	// Publishing a 5th message while sendQuota == 0 must park it rather than sending immediately.
	_, err := s.publishToClient(cl, packets.Subscription{Filter: "q/test", Qos: 1}, packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Publish, Qos: 1},
		ProtocolVersion: 5,
		TopicName:       "q/test",
		Payload:         []byte("msg-5"),
		Created:         now,
	})
	require.NoError(t, err)
	require.Equal(t, 0, len(cl.State.outbound), "new message must be parked when ReceiveMaximum is already saturated")

	// ResendInflightMessages must only send 2 unacknowledged messages, not all 5.
	br := bufio.NewReader(r)
	received := make(chan packets.Packet, 10)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			pk, err := wave2ReadPkt(br, 5)
			if err != nil {
				return
			}
			received <- pk
		}
	}()

	require.NoError(t, cl.ResendInflightMessages(true))

	got1 := <-received
	got2 := <-received
	require.True(t, got1.FixedHeader.Dup, "resent message 1 must have DUP=1")
	require.True(t, got2.FixedHeader.Dup, "resent message 2 must have DUP=1")

	select {
	case extra := <-received:
		t.Fatalf("exceeded ReceiveMaximum=2: received unexpected 3rd unacked message id=%d payload=%q", extra.PacketID, extra.Payload)
	case <-time.After(80 * time.Millisecond):
	}

	// Acking message 1 must release exactly 1 parked message (with DUP=1 since it was previously active).
	require.NoError(t, s.processPacket(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Puback},
		PacketID:    got1.PacketID,
	}))

	got3 := <-received
	require.True(t, got3.FixedHeader.Dup, "previously active message parked due to smaller ReceiveMaximum must carry DUP=1")
	require.Greater(t, got3.Properties.MessageExpiryInterval, uint32(0))
	require.Less(t, got3.Properties.MessageExpiryInterval, uint32(60), "MessageExpiryInterval must reflect elapsed time")

	_ = w.Close()
	_ = r.Close()
	<-readDone
}

// Issues #567 & #500: Oversized PUBLISH must NOT commit an outbound Topic Alias,
// and outbound Topic Alias must bind to the final outbound TopicName (including after OnPacketEncode rewrite).
func TestOutboundTopicAliasRollback567AndFinalTopic500(t *testing.T) {
	s := New(&Options{Logger: logger})
	hook := &topicRewriteEncodeHook{newTopic: "rewritten/topic"}
	require.NoError(t, s.AddHook(hook, nil))

	cl, r, w := newTestClient()
	cl.ops.hooks = s.hooks
	cl.Properties.ProtocolVersion = 5
	cl.Properties.Props.TopicAliasMaximum = 2
	cl.Properties.Props.MaximumPacketSize = 60
	cl.State.TopicAliases.Outbound = NewOutboundTopicAliases(2)

	br := bufio.NewReader(r)
	received := make(chan packets.Packet, 4)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			pk, err := wave2ReadPkt(br, 5)
			if err != nil {
				return
			}
			received <- pk
		}
	}()

	// 1. Oversized PUBLISH fails with ErrPacketTooLarge and MUST NOT commit Topic Alias 1.
	err := cl.WritePacket(packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Publish, Qos: 1},
		ProtocolVersion: 5,
		PacketID:        1,
		TopicName:       "original/topic",
		Payload:         bytes.Repeat([]byte("A"), 200),
	})
	require.ErrorIs(t, err, packets.ErrPacketTooLarge)

	// 2. Next small PUBLISH on the same topic must send the FULL final topic name + alias 1 (not empty topic!).
	err = cl.WritePacket(packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Publish, Qos: 1},
		ProtocolVersion: 5,
		PacketID:        2,
		TopicName:       "original/topic",
		Payload:         []byte("ok"),
	})
	require.NoError(t, err)

	pk1 := <-received
	require.Equal(t, "rewritten/topic", pk1.TopicName, "first delivered publish must carry full final TopicName (#567/#500)")
	require.Equal(t, uint16(1), pk1.Properties.TopicAlias)

	// 3. Subsequent PUBLISH on the same rewritten topic uses alias 1 with empty TopicName.
	err = cl.WritePacket(packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Publish, Qos: 1},
		ProtocolVersion: 5,
		PacketID:        3,
		TopicName:       "original/topic",
		Payload:         []byte("ok2"),
	})
	require.NoError(t, err)

	pk2 := <-received
	require.Equal(t, "", pk2.TopicName)
	require.Equal(t, uint16(1), pk2.Properties.TopicAlias)

	_ = w.Close()
	_ = r.Close()
	<-readDone
}

// Issue #565 (parts 2, 3, 4): MQTT 3.1.1 CONNECT/CONNACK wire conformance.
func TestMqtt311ConnectConnackConformance565(t *testing.T) {
	s := New(&Options{Logger: logger})
	require.NoError(t, s.AddHook(&testAllowHook{}, nil))
	tcp := listeners.NewTCP(listeners.Config{ID: "t565", Address: "127.0.0.1:0"})
	require.NoError(t, s.AddListener(tcp))
	require.NoError(t, s.Serve())
	defer s.Close()

	addr := tcp.Address()
	sendRaw := func(raw []byte) []byte {
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		require.NoError(t, err)
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_, err = conn.Write(raw)
		require.NoError(t, err)
		out, _ := io.ReadAll(conn)
		return out
	}

	// Part 2: WillFlag=0, WillQoS=1 (ConnectFlags=0x0a) -> close without illegal CONNACK.
	rawWillQos := []byte{0x10, 0x10, 0x00, 0x04, 'M', 'Q', 'T', 'T', 0x04, 0x0a, 0x00, 0x3c, 0x00, 0x04, 'c', '1', '_', '1'}
	require.Empty(t, sendRaw(rawWillQos), "WillFlag=0 with WillQoS=1 must disconnect without CONNACK")

	// Part 3: UserNameFlag=0, PasswordFlag=1 (ConnectFlags=0x42) -> close without illegal CONNACK.
	rawPwNoUser := []byte{0x10, 0x16, 0x00, 0x04, 'M', 'Q', 'T', 'T', 0x04, 0x42, 0x00, 0x3c, 0x00, 0x04, 'c', '1', '_', '2', 0x00, 0x04, 'p', 'a', 's', 's'}
	require.Empty(t, sendRaw(rawPwNoUser), "v3.1.1 PasswordFlag=1 without UserNameFlag=1 must disconnect without CONNACK")

	// Part 4a: Reserved flag bit set (ConnectFlags=0x03) -> close without v5 0x82 CONNACK.
	rawReserved := []byte{0x10, 0x10, 0x00, 0x04, 'M', 'Q', 'T', 'T', 0x04, 0x03, 0x00, 0x3c, 0x00, 0x04, 'c', '1', '_', '3'}
	require.Empty(t, sendRaw(rawReserved), "v3.1.1 Reserved flag bit must disconnect without illegal 0x82 CONNACK")

	// Part 4b: Unsupported ProtocolLevel=0 and ProtocolLevel=6 -> 20 02 00 01 (Unacceptable protocol version).
	for _, level := range []byte{0x00, 0x06} {
		rawBadProto := []byte{0x10, 0x10, 0x00, 0x04, 'M', 'Q', 'T', 'T', level, 0x02, 0x00, 0x3c, 0x00, 0x04, 'c', '1', '_', '4'}
		require.Equal(t, []byte{0x20, 0x02, 0x00, 0x01}, sendRaw(rawBadProto), "ProtocolLevel=%d must yield CONNACK 0x01", level)
	}

	// Part 4c: Empty ClientId with CleanSession=0 -> 20 02 00 02 (Identifier rejected).
	rawEmptyID := []byte{0x10, 0x0c, 0x00, 0x04, 'M', 'Q', 'T', 'T', 0x04, 0x00, 0x00, 0x3c, 0x00, 0x00}
	require.Equal(t, []byte{0x20, 0x02, 0x00, 0x02}, sendRaw(rawEmptyID), "v3.1.1 empty ClientId with CleanSession=0 must yield CONNACK 0x02")
}

// Issue #510: QoS 2 PUBLISH rejected via OnPublish hook with packets.Code (including wrapped error)
// must receive PUBREC, not PUBACK, and must not panic.
func TestOnPublishRejectQos2ReturnsPubrec510(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"direct packets.Code", packets.ErrQuotaExceeded},
		{"wrapped packets.Code", fmt.Errorf("rate limit: %w", packets.ErrQuotaExceeded)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(&Options{Logger: logger})
			require.NoError(t, s.AddHook(&onPublishRejectHook{err: tc.err}, nil))

			cl, r, w := newTestClient()
			cl.ops.hooks = s.hooks
			cl.Properties.ProtocolVersion = 5

			br := bufio.NewReader(r)
			done := make(chan packets.Packet, 1)
			go func() {
				pk, err := wave2ReadPkt(br, 5)
				if err == nil {
					done <- pk
				}
			}()

			err := s.processPublish(cl, packets.Packet{
				FixedHeader:     packets.FixedHeader{Type: packets.Publish, Qos: 2},
				ProtocolVersion: 5,
				PacketID:        42,
				TopicName:       "t/510",
				Payload:         []byte("x"),
			})
			require.NoError(t, err)

			ack := <-done
			require.Equal(t, packets.Pubrec, ack.FixedHeader.Type, "QoS 2 rejection must send PUBREC, not PUBACK")
			require.Equal(t, uint16(42), ack.PacketID)
			require.Equal(t, packets.ErrQuotaExceeded.Code, ack.ReasonCode)

			_ = w.Close()
			_ = r.Close()
		})
	}
}

// Issue #545: Inbound QoS 2 PUBLISH with the same PacketID as an outstanding outbound server delivery
// must NOT overwrite or delete the server delivery, and both flows must complete independently.
func TestInboundQos2DoesNotOverwriteOutboundDelivery545(t *testing.T) {
	s := newServer()
	cl, r, w := newTestClient()
	cl.Properties.ProtocolVersion = 5
	cl.State.Inflight.ResetSendQuota(5)
	cl.State.Inflight.ResetReceiveQuota(5)
	s.Clients.Add(cl)

	go func() { _, _ = io.ReadAll(r) }()

	// 1. Server creates outbound QoS 1 delivery (gets PacketID 1).
	outPk, err := s.publishToClient(cl, packets.Subscription{Filter: "a/b", Qos: 1}, packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Publish, Qos: 1},
		ProtocolVersion: 5,
		TopicName:       "a/b",
		Payload:         []byte("server delivery"),
	})
	require.NoError(t, err)
	id := outPk.PacketID
	require.Equal(t, int32(4), atomic.LoadInt32(&cl.State.Inflight.sendQuota))
	require.Equal(t, int64(1), atomic.LoadInt64(&s.Info.Inflight))

	// 2. Client sends inbound QoS 2 PUBLISH using the SAME PacketID from its own space.
	require.NoError(t, s.processPublish(cl, packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Publish, Qos: 2},
		ProtocolVersion: 5,
		TopicName:       "c/d",
		Payload:         []byte("client publish"),
		PacketID:        id,
	}))

	// Server outbound delivery MUST still be intact!
	gotOut, ok := cl.State.Inflight.Get(id)
	require.True(t, ok, "outbound server delivery must not be deleted or overwritten")
	require.Equal(t, packets.Publish, gotOut.FixedHeader.Type)
	require.Equal(t, []byte("server delivery"), gotOut.Payload)
	require.Equal(t, int64(2), atomic.LoadInt64(&s.Info.Inflight), "both outbound Publish and inbound Pubrec must be tracked")

	// 3. Client sends PUBREL for inbound QoS 2 -> completes ONLY inbound flow; outbound stays intact.
	require.NoError(t, s.processPubrel(cl, packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Pubrel, Qos: 1},
		ProtocolVersion: 5,
		PacketID:        id,
	}))
	gotOutAfterPubrel, ok := cl.State.Inflight.Get(id)
	require.True(t, ok, "PUBREL must not delete outbound server delivery sharing PacketID")
	require.Equal(t, []byte("server delivery"), gotOutAfterPubrel.Payload)
	require.Equal(t, int64(1), atomic.LoadInt64(&s.Info.Inflight))

	// 4. Client sends PUBACK for outbound QoS 1 -> completes outbound flow cleanly.
	require.NoError(t, s.processPuback(cl, packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Puback},
		ProtocolVersion: 5,
		PacketID:        id,
	}))
	_, ok = cl.State.Inflight.Get(id)
	require.False(t, ok)
	require.Equal(t, int64(0), atomic.LoadInt64(&s.Info.Inflight))

	_ = w.Close()
	_ = r.Close()
}

// Issue #541: Repeated concurrent TCP connect (including silent/half-open connections)
// racing against Server.Close() must never data-race, deadlock, or panic on double Close().
func TestServerCloseVsConnectionEstablishmentRace541(t *testing.T) {
	for iter := 0; iter < 25; iter++ {
		s := New(&Options{Logger: logger})
		require.NoError(t, s.AddHook(&testAllowHook{}, nil))
		tcp := listeners.NewTCP(listeners.Config{ID: "t541", Address: "127.0.0.1:0"})
		require.NoError(t, s.AddListener(tcp))
		require.NoError(t, s.Serve())

		addr := tcp.Address()
		var wg sync.WaitGroup
		for j := 0; j < 6; j++ {
			wg.Add(1)
			silent := j%2 == 0
			go func(silent bool) {
				defer wg.Done()
				conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
				if err != nil {
					return
				}
				defer conn.Close()
				if !silent {
					_ = wave2WritePkt(conn, packets.Packet{
						FixedHeader:     packets.FixedHeader{Type: packets.Connect},
						ProtocolVersion: 5,
						Connect: packets.ConnectParams{
							ProtocolName:     []byte("MQTT"),
							ClientIdentifier: fmt.Sprintf("r-%d-%d", iter, time.Now().UnixNano()),
							Clean:            true,
							Keepalive:        30,
						},
					})
					_, _ = io.ReadAll(conn)
				} else {
					// Half-open TCP connection without sending CONNECT: must not hang Server.Close()!
					buf := make([]byte, 16)
					_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
					_, _ = conn.Read(buf)
				}
			}(silent)
		}

		time.Sleep(time.Duration(iter%5) * time.Millisecond)

		closed := make(chan error, 1)
		go func() {
			closed <- s.Close()
		}()

		select {
		case err := <-closed:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatalf("iter %d: Server.Close() hung with active/half-open connections", iter)
		}

		// Second Close() must be idempotent and not panic.
		require.NoError(t, s.Close())
		wg.Wait()
	}
}

type slowEncodeStopHook struct {
	HookBase
	inEncode atomic.Bool
	stopped  atomic.Bool
	raced    atomic.Bool
}

func (h *slowEncodeStopHook) ID() string { return "slow-encode-stop" }
func (h *slowEncodeStopHook) Provides(b byte) bool {
	return b == OnPacketEncode || b == OnConnectAuthenticate || b == OnACLCheck
}
func (h *slowEncodeStopHook) OnConnectAuthenticate(cl *Client, pk packets.Packet) bool { return true }
func (h *slowEncodeStopHook) OnACLCheck(cl *Client, topic string, write bool) bool     { return true }
func (h *slowEncodeStopHook) OnPacketEncode(cl *Client, pk packets.Packet) packets.Packet {
	if pk.FixedHeader.Type == packets.Publish {
		h.inEncode.Store(true)
		time.Sleep(15 * time.Millisecond)
		if h.stopped.Load() {
			h.raced.Store(true)
		}
		h.inEncode.Store(false)
	}
	return pk
}
func (h *slowEncodeStopHook) Stop() error {
	h.stopped.Store(true)
	if h.inEncode.Load() {
		h.raced.Store(true)
	}
	return nil
}

// Issue #541 (B1): Server.Close() must wait for Client.WriteLoop() to exit before s.hooks.Stop() runs.
func TestServerCloseWaitsForWriteLoopBeforeHooksStop541(t *testing.T) {
	s := New(&Options{Logger: logger, InlineClient: true})
	hook := &slowEncodeStopHook{}
	require.NoError(t, s.AddHook(hook, nil))
	tcp := listeners.NewTCP(listeners.Config{ID: "t541-wl", Address: "127.0.0.1:0"})
	require.NoError(t, s.AddListener(tcp))
	require.NoError(t, s.Serve())

	conn, err := net.DialTimeout("tcp", tcp.Address(), 2*time.Second)
	require.NoError(t, err)
	defer conn.Close()

	require.NoError(t, wave2WritePkt(conn, packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Connect},
		ProtocolVersion: 5,
		Connect: packets.ConnectParams{
			ProtocolName:     []byte("MQTT"),
			ClientIdentifier: "sub-wl-541",
			Clean:            true,
			Keepalive:        30,
		},
	}))

	br := bufio.NewReader(conn)
	ack, err := wave2ReadPkt(br, 5)
	require.NoError(t, err)
	require.Equal(t, packets.Connack, ack.FixedHeader.Type)

	// Subscribe client directly and trigger outbound WriteLoop activity.
	cl, ok := s.Clients.Get("sub-wl-541")
	require.True(t, ok)
	sub := packets.Subscription{Filter: "wl/test", Qos: 1}
	s.Topics.Subscribe(cl.ID, sub)
	cl.State.Subscriptions.Add(sub.Filter, sub)

	require.NoError(t, s.Publish("wl/test", []byte("payload"), false, 1))
	// Wait briefly until WriteLoop enters OnPacketEncode.
	deadline := time.Now().Add(time.Second)
	for !hook.inEncode.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	require.NoError(t, s.Close())
	require.False(t, hook.raced.Load(), "s.hooks.Stop() must not execute while WriteLoop is still inside OnPacketEncode")
}

// Issue #560 (B2): Cloned Pubrel count exceeding reconnecting client's ReceiveMaximum must
// track negative sendQuota deficit so new PUBLISH is withheld until unacked count < ReceiveMaximum.
func TestSessionTakeoverPubrelExceedsReceiveMaximum560(t *testing.T) {
	s := newServer()

	existing := s.NewClient(nil, "t1", "pubrel-560", false)
	existing.Properties.ProtocolVersion = 5
	existing.Properties.Clean = false
	now := time.Now().Unix()
	for i := uint16(1); i <= 3; i++ {
		existing.State.Inflight.Set(packets.Packet{
			FixedHeader:     packets.FixedHeader{Type: packets.Pubrel, Qos: 1},
			ProtocolVersion: 5,
			PacketID:        i,
			Created:         now - 10 + int64(i),
			Expiry:          now + 60,
		})
	}
	existing.State.Inflight.Set(packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Publish, Qos: 1},
		ProtocolVersion: 5,
		PacketID:        4,
		TopicName:       "q/pubrel",
		Payload:         []byte("parked-4"),
		Created:         now,
		Expiry:          -1,
	})
	existing.State.Inflight.markUnsent(4)
	atomic.StoreInt64(&s.Info.Inflight, 4)
	s.Clients.Add(existing)

	cl, r, w := newTestClient()
	cl.ID = "pubrel-560"
	cl.Properties.ProtocolVersion = 5
	cl.Properties.Clean = false
	cl.Properties.Props.ReceiveMaximum = 2

	present := s.inheritClientSession(packets.Packet{
		Connect: packets.ConnectParams{ClientIdentifier: "pubrel-560", Clean: false},
	}, cl)
	require.True(t, present)
	require.Equal(t, int32(-1), atomic.LoadInt32(&cl.State.Inflight.sendQuota), "3 Pubrels with ReceiveMaximum=2 must leave sendQuota=-1")

	br := bufio.NewReader(r)
	received := make(chan packets.Packet, 4)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			pk, err := wave2ReadPkt(br, 5)
			if err != nil {
				return
			}
			received <- pk
		}
	}()

	// 1st PUBCOMP reduces unacked Pubrels from 3 -> 2 (still == ReceiveMaximum=2): must NOT send parked Publish 4 yet!
	require.NoError(t, s.processPacket(cl, packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Pubcomp},
		ProtocolVersion: 5,
		PacketID:        1,
	}))
	require.Equal(t, int32(0), atomic.LoadInt32(&cl.State.Inflight.sendQuota))
	select {
	case unexpected := <-received:
		t.Fatalf("sent packet %d while 2 Pubrels were still unacknowledged (ReceiveMaximum=2)", unexpected.PacketID)
	case <-time.After(60 * time.Millisecond):
	}

	// 2nd PUBCOMP reduces unacked Pubrels from 2 -> 1 (< ReceiveMaximum=2): now parked Publish 4 is drained!
	require.NoError(t, s.processPacket(cl, packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Pubcomp},
		ProtocolVersion: 5,
		PacketID:        2,
	}))
	got := <-received
	require.Equal(t, packets.Publish, got.FixedHeader.Type)
	require.Equal(t, uint16(4), got.PacketID)
	require.False(t, got.FixedHeader.Dup, "first wire delivery of unsent parked message must carry DUP=0")

	_ = w.Close()
	_ = r.Close()
	<-readDone
}
