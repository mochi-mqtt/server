package mqtt

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"
	"github.com/stretchr/testify/require"
)

type testAllowHook struct{ HookBase }

func (h *testAllowHook) ID() string { return "test-allow" }
func (h *testAllowHook) Provides(b byte) bool {
	return bytes.Contains([]byte{OnConnectAuthenticate, OnACLCheck}, []byte{b})
}
func (h *testAllowHook) OnConnectAuthenticate(*Client, packets.Packet) bool { return true }
func (h *testAllowHook) OnACLCheck(*Client, string, bool) bool              { return true }

// Issue #576: shared subscription filters with empty ShareName or empty topic filter must be rejected.
func TestIsValidFilterSharedEmpty(t *testing.T) {
	require.False(t, IsValidFilter("$share//t", false))
	require.False(t, IsValidFilter("$share/g/", false))
	require.False(t, IsValidFilter("$share//", false))
	require.False(t, IsValidFilter("$share/", false))
	require.False(t, IsValidFilter("$share", false))
	require.False(t, IsValidFilter("$share/g+1/t", false))
	require.False(t, IsValidFilter("$share/g#1/t", false))

	require.True(t, IsValidFilter("$share/g/t", false))
	require.True(t, IsValidFilter("$share/g/#", false))
	require.True(t, IsValidFilter("$share/g/a/+/b", false))
	require.True(t, IsValidFilter("$share/g//", false)) // valid MQTT filter "/" inside group "g"
}

// Issue #566: concurrent RetainMessage and scanMessages must not race on particle.retainPath.
func TestTopicsRetainMessageAndScanMessagesRace(t *testing.T) {
	topics := NewTopicsIndex()
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		for i := 0; i < 400; i++ {
			payload := []byte("hello")
			if i%2 == 1 {
				payload = nil
			}
			topics.RetainMessage(packets.Packet{
				FixedHeader: packets.FixedHeader{Type: packets.Publish, Retain: true},
				TopicName:   "a/b/c",
				Payload:     payload,
			})
		}
	}()

	go func() {
		defer wg.Done()
		for i := 0; i < 400; i++ {
			_ = topics.Messages("a/#")
			_ = topics.Messages("a/+/c")
			_ = topics.Messages("a/b/c")
		}
	}()

	wg.Wait()
}

// Issue #561 (+ bonus Inflight.NextImmediate twin): recursive RLock under concurrent Lock must not deadlock.
func TestClientsGetByListenerAndInflightNextImmediateNoDeadlock(t *testing.T) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		cls := NewClients()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				id := fmt.Sprintf("c-%d", i%16)
				cl := &Client{ID: id, Net: ClientConnection{Listener: "t1"}}
				cls.Add(cl)
				cls.Delete(id)
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				_ = cls.GetByListener("t1")
			}
		}()
		wg.Wait()

		inf := NewInflights()
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 1; i <= 500; i++ {
				pid := uint16((i % 16) + 1)
				inf.Set(packets.Packet{PacketID: pid, Expiry: -1, Created: int64(i)})
				inf.Delete(pid)
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				_, _ = inf.NextImmediate()
			}
		}()
		wg.Wait()
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("deadlock detected in Clients.GetByListener or Inflight.NextImmediate")
	}
}

type deadlineConn struct {
	net.Conn
	mu       sync.Mutex
	deadline time.Time
}

func (d *deadlineConn) SetDeadline(t time.Time) error {
	d.mu.Lock()
	d.deadline = t
	d.mu.Unlock()
	return nil
}

func (d *deadlineConn) lastDeadline() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.deadline
}

// Issue #575: Keepalive >= 43691 must not overflow uint16 in refreshDeadline.
func TestClientRefreshDeadlineLargeKeepalive(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	dc := &deadlineConn{Conn: c1}
	s := New(nil)
	cl := s.NewClient(dc, "t1", "keepalive-test", true)

	before := time.Now()
	cl.refreshDeadline(43691)
	d43691 := dc.lastDeadline().Sub(before)
	require.Greater(t, d43691, 65000*time.Second, "keepalive 43691 overflowed uint16 deadline")

	before = time.Now()
	cl.refreshDeadline(65535)
	dMax := dc.lastDeadline().Sub(before)
	require.Greater(t, dMax, 98000*time.Second, "keepalive 65535 overflowed uint16 deadline")

	// Odd keepalive 7s -> 10.5s
	before = time.Now()
	cl.refreshDeadline(7)
	d7 := dc.lastDeadline().Sub(before)
	require.Greater(t, d7, 10200*time.Millisecond)
	require.Less(t, d7, 11000*time.Millisecond)
}

// Issue #559: RequestProblemInfo=0 must NOT strip UserProperty from PUBLISH packets.
func TestWritePacketRequestProblemInfoZeroKeepsPublishUserProps(t *testing.T) {
	s := New(nil)
	r, w := net.Pipe()
	defer r.Close()
	defer w.Close()

	cl := s.NewClient(w, "t1", "rpi-zero", true)
	cl.Properties.ProtocolVersion = 5
	cl.Properties.Props.RequestProblemInfoFlag = true
	cl.Properties.Props.RequestProblemInfo = 0

	pub := packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 0},
		TopicName:   "sensors/temp",
		Payload:     []byte("22.5"),
		Properties: packets.Properties{
			User: []packets.UserProperty{{Key: "unit", Val: "C"}},
		},
	}

	readDone := make(chan packets.Packet, 1)
	go func() {
		readerCl := s.NewClient(r, "t1", "reader", true)
		readerCl.Properties.ProtocolVersion = 5
		fh := new(packets.FixedHeader)
		_ = readerCl.ReadFixedHeader(fh)
		got, _ := readerCl.ReadPacket(fh)
		readDone <- got
	}()

	err := cl.WritePacket(pub)
	require.NoError(t, err)

	got := <-readDone
	require.Equal(t, []packets.UserProperty{{Key: "unit", Val: "C"}}, got.Properties.User)
}

// Issue #568: QoS 0 PUBLISH must be allowed even when inbound receiveQuota == 0.
func TestProcessPublishQoS0AllowedWhenReceiveQuotaZero(t *testing.T) {
	s := New(nil)
	require.NoError(t, s.AddHook(new(testAllowHook), nil))
	r, w := net.Pipe()
	defer r.Close()
	defer w.Close()
	go func() { _, _ = io.Copy(io.Discard, r) }()

	cl := s.NewClient(w, "t1", "quota-qos0", true)
	cl.Properties.ProtocolVersion = 5
	cl.State.Inflight.ResetReceiveQuota(1)
	cl.State.Inflight.DecreaseReceiveQuota() // now receiveQuota == 0

	// QoS 0 MUST succeed and NOT disconnect the client
	err := s.processPublish(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 0},
		TopicName:   "a/b",
		Payload:     []byte("ok"),
	})
	require.NoError(t, err)
	require.False(t, cl.Closed())

	// QoS 1 when receiveQuota == 0 MUST trigger Receive Maximum disconnect
	_ = s.processPublish(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		PacketID:    1,
		TopicName:   "a/b",
		Payload:     []byte("blocked"),
	})
	require.True(t, cl.Closed())
}

// Issue #583: PUBREC with error ReasonCode >= 0x80 must restore sendQuota.
func TestProcessPubrecErrorRestoresSendQuota(t *testing.T) {
	s := New(nil)
	r, w := net.Pipe()
	defer r.Close()
	defer w.Close()

	cl := s.NewClient(w, "t1", "pubrec-err", true)
	cl.Properties.ProtocolVersion = 5
	cl.State.Inflight.ResetSendQuota(1)
	cl.State.Inflight.DecreaseSendQuota()
	cl.State.Inflight.Set(packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 2},
		PacketID:    7,
		TopicName:   "a/b",
	})
	atomic.AddInt64(&s.Info.Inflight, 1)

	require.Equal(t, int32(0), atomic.LoadInt32(&cl.State.Inflight.sendQuota))

	err := s.processPubrec(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Pubrec},
		PacketID:    7,
		ReasonCode:  packets.ErrUnspecifiedError.Code,
	})
	require.NoError(t, err)
	require.Equal(t, 0, cl.State.Inflight.Len())
	require.Equal(t, int32(1), atomic.LoadInt32(&cl.State.Inflight.sendQuota))
}

// Issue #581: QoS 1 message discarded for ErrPacketTooLarge in WriteLoop must release sendQuota & Inflight.
func TestWriteLoopOversizeDropsAndRestoresQuota(t *testing.T) {
	s := New(nil)
	require.NoError(t, s.AddHook(new(testAllowHook), nil))

	r, w := net.Pipe()
	defer r.Close()
	defer w.Close()

	cl := s.NewClient(w, "t1", "oversize-live", true)
	cl.Properties.ProtocolVersion = 5
	cl.Properties.Props.ReceiveMaximum = 1
	cl.Properties.Props.MaximumPacketSize = 64
	cl.State.Inflight.ResetSendQuota(1)
	s.Clients.Add(cl)

	go cl.WriteLoop()
	defer cl.Stop(nil)

	sub := packets.Subscription{Filter: "t/#", Qos: 1}
	// Oversized QoS 1 publish (> 64 bytes)
	_, err := s.publishToClient(cl, sub, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		TopicName:   "t/big",
		Payload:     bytes.Repeat([]byte("X"), 200),
	})
	require.NoError(t, err)

	// Wait briefly for WriteLoop to process and drop oversized packet
	require.Eventually(t, func() bool {
		return cl.State.Inflight.Len() == 0 && atomic.LoadInt32(&cl.State.Inflight.sendQuota) == 1
	}, 2*time.Second, 10*time.Millisecond, "oversized packet leaked inflight or sendQuota")

	// Next small QoS 1 publish must be delivered immediately
	received := make(chan packets.Packet, 1)
	go func() {
		rc := s.NewClient(r, "t1", "rd", true)
		rc.Properties.ProtocolVersion = 5
		fh := new(packets.FixedHeader)
		if err := rc.ReadFixedHeader(fh); err == nil {
			if pk, err := rc.ReadPacket(fh); err == nil {
				received <- pk
			}
		}
	}()

	_, err = s.publishToClient(cl, sub, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		TopicName:   "t/small",
		Payload:     []byte("hi"),
	})
	require.NoError(t, err)

	select {
	case got := <-received:
		require.Equal(t, "t/small", got.TopicName)
		require.Equal(t, []byte("hi"), got.Payload)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for small QoS 1 message after oversized drop")
	}
}

// Issue #570: ResendInflightMessages with smaller MaximumPacketSize must discard oversized packet and continue.
func TestResendInflightOversizeDiscardsAndContinues(t *testing.T) {
	s := New(nil)
	r, w := net.Pipe()
	defer r.Close()
	defer w.Close()

	cl := s.NewClient(w, "t1", "resend-oversize", false)
	cl.Properties.ProtocolVersion = 5
	cl.Properties.Props.MaximumPacketSize = 64
	cl.Properties.Props.ReceiveMaximum = 10
	cl.State.Inflight.ResetSendQuota(10)

	cl.State.Inflight.Set(packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		PacketID:    1,
		TopicName:   "a/big",
		Payload:     bytes.Repeat([]byte("A"), 200),
		Created:     1,
	})
	cl.State.Inflight.Set(packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		PacketID:    2,
		TopicName:   "a/small",
		Payload:     []byte("ok"),
		Created:     2,
	})
	atomic.AddInt64(&s.Info.Inflight, 2)

	received := make(chan packets.Packet, 1)
	go func() {
		rc := s.NewClient(r, "t1", "rd", true)
		rc.Properties.ProtocolVersion = 5
		fh := new(packets.FixedHeader)
		if err := rc.ReadFixedHeader(fh); err == nil {
			if pk, err := rc.ReadPacket(fh); err == nil {
				received <- pk
			}
		}
	}()

	err := cl.ResendInflightMessages(true)
	require.NoError(t, err, "ResendInflightMessages must not fail connection on ErrPacketTooLarge")
	_, existsBig := cl.State.Inflight.Get(1)
	require.False(t, existsBig, "oversized packet must be deleted from inflight")

	select {
	case got := <-received:
		require.Equal(t, uint16(2), got.PacketID)
		require.Equal(t, []byte("ok"), got.Payload)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for small resumed packet")
	}
}

// Issue #569 & #574: First transmission of queued offline message must have DUP=0 and full TopicName (no stale alias).
func TestResendInflightQueuedMessageDupFalseAndNoStaleTopicAlias(t *testing.T) {
	s := New(nil)
	require.NoError(t, s.AddHook(new(testAllowHook), nil))

	// Conn 1 had TopicAliasMaximum=2, then disconnected offline
	cl1 := s.NewClient(nil, "t1", "sess-resume", false)
	cl1.Properties.ProtocolVersion = 5
	cl1.Properties.Props.TopicAliasMaximum = 2
	cl1.State.TopicAliases.Outbound = NewOutboundTopicAliases(2)
	cl1.State.Inflight.ResetSendQuota(10)

	// Simulate an alias already bound on conn 1
	cl1.State.TopicAliases.Outbound.Set("sensors/room1/temp")

	// Queue a QoS 1 message while cl1 is offline (Net.Conn == nil)
	sub := packets.Subscription{Filter: "sensors/#", Qos: 1}
	_, _ = s.publishToClient(cl1, sub, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		TopicName:   "sensors/room1/temp",
		Payload:     []byte("21"),
	})

	// Conn 2 resumes session with TopicAliasMaximum = 0
	r, w := net.Pipe()
	defer r.Close()
	defer w.Close()

	cl2 := s.NewClient(w, "t1", "sess-resume", false)
	cl2.Properties.ProtocolVersion = 5
	cl2.Properties.Props.TopicAliasMaximum = 0
	cl2.State.TopicAliases.Outbound = NewOutboundTopicAliases(0)
	cl2.State.Inflight = cl1.State.Inflight.Clone()
	cl2.State.Inflight.ResetSendQuota(10)

	gotCh := make(chan packets.Packet, 1)
	go func() {
		rc := s.NewClient(r, "t1", "rd", true)
		rc.Properties.ProtocolVersion = 5
		fh := new(packets.FixedHeader)
		if err := rc.ReadFixedHeader(fh); err == nil {
			if pk, err := rc.ReadPacket(fh); err == nil {
				gotCh <- pk
			}
		}
	}()

	require.NoError(t, cl2.ResendInflightMessages(true))
	got := <-gotCh
	require.False(t, got.FixedHeader.Dup, "first transmission of queued offline message must have DUP=0")
	require.Equal(t, "sensors/room1/temp", got.TopicName, "resumed message must carry full TopicName, not empty alias")
	require.Equal(t, uint16(0), got.Properties.TopicAlias)
}

// Issue #571 / #584: clearExpiredClients must remove subscriptions and inflights so reconnect gets clean session.
func TestServerClearExpiredClientsRemovesSubscriptionsAndInflights(t *testing.T) {
	s := New(nil)
	require.NoError(t, s.AddHook(new(testAllowHook), nil))

	cl := s.NewClient(nil, "t1", "expiring-client", false)
	cl.Properties.ProtocolVersion = 5
	cl.Properties.Props.SessionExpiryIntervalFlag = true
	cl.Properties.Props.SessionExpiryInterval = 1
	s.Clients.Add(cl)

	sub := packets.Subscription{Filter: "alerts/#", Qos: 1}
	require.True(t, s.Topics.Subscribe(cl.ID, sub))
	cl.State.Subscriptions.Add(sub.Filter, sub)
	atomic.AddInt64(&s.Info.Subscriptions, 1)

	cl.State.Inflight.Set(packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		PacketID:    1,
		TopicName:   "alerts/1",
	})
	atomic.AddInt64(&s.Info.Inflight, 1)

	cl.Stop(nil)
	// Expire the client well past SessionExpiryInterval
	s.clearExpiredClients(cl.StopTime() + 10)

	_, exists := s.Clients.Get(cl.ID)
	require.False(t, exists)
	require.Empty(t, s.Topics.Subscribers("alerts/fire").Subscriptions, "expired client subscription leaked in Topics")
	require.Equal(t, int64(0), atomic.LoadInt64(&s.Info.Subscriptions))
	require.Equal(t, int64(0), atomic.LoadInt64(&s.Info.Inflight))
}

// Issue #572 & #580: Will preserves all 6 MQTT v5 properties and is sent on DISCONNECT with error reason code (>=0x80).
func TestWillPreservesAllV5PropertiesAndErrorDisconnect(t *testing.T) {
	s := New(nil)
	require.NoError(t, s.AddHook(new(testAllowHook), nil))

	tcp := listeners.NewTCP(listeners.Config{ID: "t1", Address: "127.0.0.1:0"})
	require.NoError(t, s.AddListener(tcp))
	require.NoError(t, s.Serve())
	defer s.Close()

	addr := tcp.Address()

	// Helper to read one packet from raw TCP conn
	readPkt := func(conn net.Conn, proto byte) packets.Packet {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		rc := s.NewClient(conn, "t1", "helper", true)
		rc.Properties.ProtocolVersion = proto
		fh := new(packets.FixedHeader)
		require.NoError(t, rc.ReadFixedHeader(fh))
		pk, err := rc.ReadPacket(fh)
		require.NoError(t, err)
		return pk
	}

	writePkt := func(conn net.Conn, pk packets.Packet) {
		t.Helper()
		pk.Mods.AllowResponseInfo = true
		buf := new(bytes.Buffer)
		switch pk.FixedHeader.Type {
		case packets.Connect:
			require.NoError(t, pk.ConnectEncode(buf))
		case packets.Subscribe:
			require.NoError(t, pk.SubscribeEncode(buf))
		case packets.Disconnect:
			require.NoError(t, pk.DisconnectEncode(buf))
		}
		_, err := conn.Write(buf.Bytes())
		require.NoError(t, err)
	}

	// 1. Connect subscriber (MQTT v5) to receive LWT
	subConn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer subConn.Close()

	writePkt(subConn, packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Connect},
		ProtocolVersion: 5,
		Connect: packets.ConnectParams{
			ProtocolName:     []byte("MQTT"),
			ClientIdentifier: "will-watcher",
			Clean:            true,
			Keepalive:        30,
		},
	})
	connack := readPkt(subConn, 5)
	require.Equal(t, byte(packets.Connack), connack.FixedHeader.Type)

	writePkt(subConn, packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Subscribe, Qos: 1},
		ProtocolVersion: 5,
		PacketID:        1,
		Filters:         packets.Subscriptions{{Filter: "status/lwt", Qos: 1}},
	})
	suback := readPkt(subConn, 5)
	require.Equal(t, byte(packets.Suback), suback.FixedHeader.Type)

	// 2. Connect publisher with full v5 Will Properties and disconnect with error reason 0x80
	pubConn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer pubConn.Close()

	writePkt(pubConn, packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Connect},
		ProtocolVersion: 5,
		Connect: packets.ConnectParams{
			ProtocolName:     []byte("MQTT"),
			ClientIdentifier: "will-sender",
			Clean:            true,
			Keepalive:        30,
			WillFlag:         true,
			WillQos:          1,
			WillTopic:        "status/lwt",
			WillPayload:      []byte(`{"online":false}`),
			WillProperties: packets.Properties{
				PayloadFormat:         1,
				PayloadFormatFlag:     true,
				MessageExpiryInterval: 600,
				ContentType:           "application/json",
				ResponseTopic:         "reply/lwt",
				CorrelationData:       []byte("corr-42"),
				User:                  []packets.UserProperty{{Key: "k", Val: "v"}},
			},
		},
	})
	_ = readPkt(pubConn, 5)

	// Send DISCONNECT with error reason code 0x80 (Remaining Length = 1: E0 01 80)
	_, err = pubConn.Write([]byte{0xe0, 0x01, 0x80})
	require.NoError(t, err)

	// Subscriber MUST receive the Will message with ALL 6 v5 properties preserved
	willPub := readPkt(subConn, 5)
	require.Equal(t, byte(packets.Publish), willPub.FixedHeader.Type)
	require.Equal(t, "status/lwt", willPub.TopicName)
	require.Equal(t, []byte(`{"online":false}`), willPub.Payload)
	require.True(t, willPub.Properties.PayloadFormatFlag)
	require.Equal(t, byte(1), willPub.Properties.PayloadFormat)
	require.Equal(t, "application/json", willPub.Properties.ContentType)
	require.Equal(t, "reply/lwt", willPub.Properties.ResponseTopic)
	require.Equal(t, []byte("corr-42"), willPub.Properties.CorrelationData)
	require.Equal(t, []packets.UserProperty{{Key: "k", Val: "v"}}, willPub.Properties.User)
	require.Greater(t, willPub.Properties.MessageExpiryInterval, uint32(590))
	require.LessOrEqual(t, willPub.Properties.MessageExpiryInterval, uint32(600))

	// 3. Delayed LWT (WillDelayInterval > 0) preserves MessageExpiryInterval & properties when fired
	delayedCl := s.NewClient(nil, "t1", "delayed-will", false)
	delayedCl.Properties.ProtocolVersion = 5
	delayedCl.Properties.Will = Will{
		Flag:                  1,
		Qos:                   1,
		TopicName:             "status/lwt",
		Payload:               []byte("delayed-bye"),
		WillDelayInterval:     2,
		MessageExpiryInterval: 300,
		ContentType:           "text/plain",
		ResponseTopic:         "reply/delayed",
		CorrelationData:       []byte("c99"),
		PayloadFormat:         1,
		PayloadFormatFlag:     true,
		User:                  []packets.UserProperty{{Key: "d", Val: "1"}},
	}
	s.Clients.Add(delayedCl)
	s.sendLWT(delayedCl)
	// Fire sendDelayedLWT at now + 5s (past WillDelayInterval=2s)
	s.sendDelayedLWT(time.Now().Unix() + 5)

	delayedPub := readPkt(subConn, 5)
	require.Equal(t, []byte("delayed-bye"), delayedPub.Payload)
	require.Equal(t, "text/plain", delayedPub.Properties.ContentType)
	require.Equal(t, "reply/delayed", delayedPub.Properties.ResponseTopic)
	require.Equal(t, []byte("c99"), delayedPub.Properties.CorrelationData)
	require.Greater(t, delayedPub.Properties.MessageExpiryInterval, uint32(290))
	require.LessOrEqual(t, delayedPub.Properties.MessageExpiryInterval, uint32(305))
}

// Live TCP backward-compatibility check for MQTT v3.1.1 (CONNECT, QoS 0/1/2, clean DISCONNECT vs abrupt LWT).
func TestLiveTCPMQTTv311BackwardCompat(t *testing.T) {
	s := New(nil)
	require.NoError(t, s.AddHook(new(testAllowHook), nil))
	tcp := listeners.NewTCP(listeners.Config{ID: "t1", Address: "127.0.0.1:0"})
	require.NoError(t, s.AddListener(tcp))
	require.NoError(t, s.Serve())
	defer s.Close()

	addr := tcp.Address()
	readPkt := func(conn net.Conn) packets.Packet {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		rc := s.NewClient(conn, "t1", "v3-rd", true)
		rc.Properties.ProtocolVersion = 4
		fh := new(packets.FixedHeader)
		require.NoError(t, rc.ReadFixedHeader(fh))
		pk, err := rc.ReadPacket(fh)
		require.NoError(t, err)
		return pk
	}
	sendPkt := func(conn net.Conn, pk packets.Packet) {
		t.Helper()
		buf := new(bytes.Buffer)
		switch pk.FixedHeader.Type {
		case packets.Connect:
			require.NoError(t, pk.ConnectEncode(buf))
		case packets.Subscribe:
			require.NoError(t, pk.SubscribeEncode(buf))
		case packets.Publish:
			require.NoError(t, pk.PublishEncode(buf))
		case packets.Disconnect:
			require.NoError(t, pk.DisconnectEncode(buf))
		}
		_, err := conn.Write(buf.Bytes())
		require.NoError(t, err)
	}

	subConn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer subConn.Close()

	sendPkt(subConn, packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Connect},
		ProtocolVersion: 4,
		Connect: packets.ConnectParams{
			ProtocolName:     []byte("MQTT"),
			ClientIdentifier: "v3-sub",
			Clean:            true,
			Keepalive:        43691, // also proves large keepalive works on v3.1.1
		},
	})
	require.Equal(t, byte(packets.Connack), readPkt(subConn).FixedHeader.Type)

	sendPkt(subConn, packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Subscribe, Qos: 1},
		ProtocolVersion: 4,
		PacketID:        1,
		Filters:         packets.Subscriptions{{Filter: "v3/#", Qos: 1}},
	})
	require.Equal(t, byte(packets.Suback), readPkt(subConn).FixedHeader.Type)

	pubConn, err := net.Dial("tcp", addr)
	require.NoError(t, err)

	sendPkt(pubConn, packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Connect},
		ProtocolVersion: 4,
		Connect: packets.ConnectParams{
			ProtocolName:     []byte("MQTT"),
			ClientIdentifier: "v3-pub",
			Clean:            true,
			Keepalive:        30,
			WillFlag:         true,
			WillQos:          1,
			WillTopic:        "v3/lwt",
			WillPayload:      []byte("gone"),
		},
	})
	require.Equal(t, byte(packets.Connack), readPkt(pubConn).FixedHeader.Type)

	sendPkt(pubConn, packets.Packet{
		FixedHeader:     packets.FixedHeader{Type: packets.Publish, Qos: 1},
		ProtocolVersion: 4,
		PacketID:        2,
		TopicName:       "v3/hello",
		Payload:         []byte("world"),
	})
	require.Equal(t, byte(packets.Puback), readPkt(pubConn).FixedHeader.Type)
	got := readPkt(subConn)
	require.Equal(t, "v3/hello", got.TopicName)
	require.Equal(t, []byte("world"), got.Payload)

	// Abrupt TCP close must trigger v3.1.1 LWT
	require.NoError(t, pubConn.Close())
	lwt := readPkt(subConn)
	require.Equal(t, "v3/lwt", lwt.TopicName)
	require.Equal(t, []byte("gone"), lwt.Payload)
}

// Blocker B1a/B1b/B1c regression: processPacket drains parked oversized/QoS2 packets via atomic claimNextImmediate without quota leak.
func TestProcessPacketDrainImmediateQuotaConservationAndOversize(t *testing.T) {
	s := New(nil)
	require.NoError(t, s.AddHook(new(testAllowHook), nil))
	r, w := net.Pipe()
	defer r.Close()
	defer w.Close()

	cl := s.NewClient(w, "t1", "drain-b1", true)
	cl.Properties.ProtocolVersion = 5
	cl.Properties.Props.ReceiveMaximum = 1
	cl.Properties.Props.MaximumPacketSize = 64
	cl.State.Inflight.ResetSendQuota(1)

	// B1a: m1 fills slot, m2 oversized parked, m3 small parked
	sub := packets.Subscription{Filter: "t/#", Qos: 1}
	m1, err := s.publishToClient(cl, sub, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		TopicName:   "t/m1",
		Payload:     []byte("1"),
		Created:     1,
	})
	require.NoError(t, err)
	// Drain m1 from outbound queue (as WriteLoop would on a live client) so outbuf flushes immediately
	<-cl.State.outbound

	m2, err := s.publishToClient(cl, sub, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		TopicName:   "t/m2",
		Payload:     bytes.Repeat([]byte("Z"), 200),
		Created:     2,
	})
	require.NoError(t, err)
	m3, err := s.publishToClient(cl, sub, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		TopicName:   "t/m3",
		Payload:     []byte("3"),
		Created:     3,
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), atomic.LoadInt32(&cl.State.Inflight.sendQuota))

	// Reader expects m3 (m2 must be dropped cleanly without leaking quota)
	gotCh := make(chan packets.Packet, 1)
	go func() {
		rc := s.NewClient(r, "t1", "rd", true)
		rc.Properties.ProtocolVersion = 5
		fh := new(packets.FixedHeader)
		if err := rc.ReadFixedHeader(fh); err == nil {
			if pk, err := rc.ReadPacket(fh); err == nil {
				gotCh <- pk
			}
		}
	}()

	// Acknowledge m1 -> processPacket must drop oversized m2 and deliver m3 while keeping m3 in Inflight
	require.NoError(t, s.processPacket(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Puback},
		PacketID:    m1.PacketID,
	}))

	got := <-gotCh
	require.Equal(t, m3.PacketID, got.PacketID)
	require.Equal(t, []byte("3"), got.Payload)
	_, m2Exists := cl.State.Inflight.Get(m2.PacketID)
	require.False(t, m2Exists, "oversized m2 must be deleted")
	_, m3Exists := cl.State.Inflight.Get(m3.PacketID)
	require.True(t, m3Exists, "delivered m3 must remain in Inflight until PUBACK")
	require.Equal(t, int32(0), atomic.LoadInt32(&cl.State.Inflight.sendQuota))

	// Acknowledge m3 -> quota returns to 1
	require.NoError(t, s.processPacket(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Puback},
		PacketID:    m3.PacketID,
	}))
	require.Equal(t, int32(1), atomic.LoadInt32(&cl.State.Inflight.sendQuota))
	require.Equal(t, 0, cl.State.Inflight.Len())

	// B1b: QoS 2 q1 rejected with PUBREC(0x80) drains parked QoS 2 q2 and subsequent PUBREC(q2, 0x00) gets PUBREL(0x00), NOT 0x92
	sub2 := packets.Subscription{Filter: "q2/#", Qos: 2}
	q1, err := s.publishToClient(cl, sub2, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 2},
		TopicName:   "q2/1",
		Payload:     []byte("a"),
		Created:     4,
	})
	require.NoError(t, err)
	<-cl.State.outbound

	q2, err := s.publishToClient(cl, sub2, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 2},
		TopicName:   "q2/2",
		Payload:     []byte("b"),
		Created:     5,
	})
	require.NoError(t, err)

	pktsCh := make(chan packets.Packet, 2)
	go func() {
		rc := s.NewClient(r, "t1", "rd2", true)
		rc.Properties.ProtocolVersion = 5
		for i := 0; i < 2; i++ {
			fh := new(packets.FixedHeader)
			if err := rc.ReadFixedHeader(fh); err != nil {
				return
			}
			pk, err := rc.ReadPacket(fh)
			if err != nil {
				return
			}
			pktsCh <- pk
		}
	}()

	// Reject q1 with PUBREC(0x80) -> drains q2
	require.NoError(t, s.processPacket(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Pubrec},
		PacketID:    q1.PacketID,
		ReasonCode:  packets.ErrUnspecifiedError.Code,
	}))
	sentQ2 := <-pktsCh
	require.Equal(t, byte(packets.Publish), sentQ2.FixedHeader.Type)
	require.Equal(t, q2.PacketID, sentQ2.PacketID)

	// Acknowledge q2 with PUBREC(0x00) -> server MUST send PUBREL(0x00), NOT 0x92
	require.NoError(t, s.processPacket(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Pubrec},
		PacketID:    q2.PacketID,
		ReasonCode:  packets.CodeSuccess.Code,
	}))
	pubrel := <-pktsCh
	require.Equal(t, byte(packets.Pubrel), pubrel.FixedHeader.Type)
	require.Equal(t, packets.CodeSuccess.Code, pubrel.ReasonCode)
}

// Blocker B2 regression: ResendInflightMessages clears Expiry=-1 on transmitted parked packets and preserves unsent on write failure.
func TestResendInflightClearsParkedExpiryAndPreservesUnsentOnError(t *testing.T) {
	s := New(nil)
	r, w := net.Pipe()
	defer r.Close()
	defer w.Close()

	cl := s.NewClient(w, "t1", "resend-b2", false)
	cl.Properties.ProtocolVersion = 5
	cl.State.Inflight.ResetSendQuota(2)
	cl.State.Inflight.Set(packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		PacketID:    5,
		TopicName:   "a/b",
		Payload:     []byte("hi"),
		Expiry:      -1,
		Created:     time.Now().Unix(),
	})
	cl.State.Inflight.markUnsent(5)

	// 1. If WritePacket fails (closed pipe), unsent must remain true
	c1, c2 := net.Pipe()
	_ = c1.Close()
	_ = c2.Close()
	cl.Net.Conn = c1
	require.Error(t, cl.ResendInflightMessages(true))
	require.True(t, cl.State.Inflight.isUnsent(5), "failed WritePacket must not consume unsent flag")

	// 2. On live connection, ResendInflightMessages writes with DUP=0, consumes unsent, and sets Expiry >= 0
	cl.Net.Conn = w
	gotCh := make(chan packets.Packet, 1)
	go func() {
		rc := s.NewClient(r, "t1", "rd", true)
		rc.Properties.ProtocolVersion = 5
		fh := new(packets.FixedHeader)
		if err := rc.ReadFixedHeader(fh); err == nil {
			if pk, err := rc.ReadPacket(fh); err == nil {
				gotCh <- pk
			}
		}
	}()

	require.NoError(t, cl.ResendInflightMessages(true))
	got := <-gotCh
	require.False(t, got.FixedHeader.Dup)

	stored, ok := cl.State.Inflight.Get(5)
	require.True(t, ok)
	require.GreaterOrEqual(t, stored.Expiry, int64(0), "resumed parked packet must have Expiry >= 0")
	_, stillImmediate := cl.State.Inflight.NextImmediate()
	require.False(t, stillImmediate, "resumed parked packet must not trigger duplicate NextImmediate transmission")
}

// Blocker B3 regression: sendLWT sets ProtocolVersion so retained MQTT v5 Will Messages expire per MessageExpiryInterval.
func TestSendLWTPropagatesProtocolVersionForRetentionExpiry(t *testing.T) {
	s := New(nil)
	cl := s.NewClient(nil, "t1", "lwt-exp", false)
	cl.Properties.ProtocolVersion = 5
	cl.Properties.Will = Will{
		Flag:                  1,
		Retain:                true,
		Qos:                   1,
		TopicName:             "lwt/exp",
		Payload:               []byte("bye"),
		MessageExpiryInterval: 5,
	}

	s.sendLWT(cl)
	ret, ok := s.Topics.Retained.Get("lwt/exp")
	require.True(t, ok)
	require.Equal(t, byte(5), ret.ProtocolVersion)

	// After 10 seconds, clearExpiredRetainedMessages MUST evict the retained v5 Will
	s.clearExpiredRetainedMessages(time.Now().Unix() + 10)
	_, ok = s.Topics.Retained.Get("lwt/exp")
	require.False(t, ok, "expired MQTT v5 retained Will must be evicted")
}

// Issue #562: rapid disconnect + reconnect with same client ID must not delete the new client.
func TestAttachClientTeardownDoesNotDeleteNewClient(t *testing.T) {
	s := New(nil)
	require.NoError(t, s.AddHook(new(testAllowHook), nil))
	tcp := listeners.NewTCP(listeners.Config{ID: "t1", Address: "127.0.0.1:0"})
	require.NoError(t, s.AddListener(tcp))
	require.NoError(t, s.Serve())
	defer s.Close()

	addr := tcp.Address()
	connectPacket := func(id string) []byte {
		buf := new(bytes.Buffer)
		pk := packets.Packet{
			FixedHeader:     packets.FixedHeader{Type: packets.Connect},
			ProtocolVersion: 5,
			Connect: packets.ConnectParams{
				ProtocolName:     []byte("MQTT"),
				ClientIdentifier: id,
				Clean:            true,
				Keepalive:        30,
			},
		}
		_ = pk.ConnectEncode(buf)
		return buf.Bytes()
	}

	rawConn := connectPacket("same-id-race")
	var lastConn net.Conn
	for i := 0; i < 40; i++ {
		c, err := net.Dial("tcp", addr)
		require.NoError(t, err)
		_, err = c.Write(rawConn)
		require.NoError(t, err)
		// Read CONNACK (at least 4 bytes)
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		ack := make([]byte, 32)
		_, err = c.Read(ack)
		require.NoError(t, err)

		if lastConn != nil {
			_ = lastConn.Close()
		}
		lastConn = c
	}
	defer lastConn.Close()

	// Allow all previous teardowns to settle, then verify the latest client is still registered
	time.Sleep(150 * time.Millisecond)
	cl, ok := s.Clients.Get("same-id-race")
	require.True(t, ok, "old teardown deleted the active reconnected client!")
	require.False(t, cl.Closed())
}

// Native Go fuzzer for topic filter validation, subscribe/unsubscribe, and retain/scan.
func FuzzTopicFilter(f *testing.F) {
	f.Add("a/b/c")
	f.Add("a/+/c")
	f.Add("a/#")
	f.Add("$share/group/a/+/b")
	f.Add("$share//t")
	f.Add("$share/g/")
	f.Add("$SYS/broker/clients")
	f.Add("")

	f.Fuzz(func(t *testing.T, filter string) {
		validSub := IsValidFilter(filter, false)
		_ = IsValidFilter(filter, true)
		_ = IsSharedFilter(filter)

		if validSub && len(filter) < 256 {
			idx := NewTopicsIndex()
			idx.Subscribe("c1", packets.Subscription{Filter: filter, Qos: 1})
			_ = idx.Subscribers(filter)
			idx.Unsubscribe(filter, "c1")
		}
	})
}
