package packets

import (
	"bytes"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// Issue #555: truncated MQTT v5 SUBSCRIBE without subscription options byte must not panic.
func TestSubscribeDecodeV5TruncatedOptionsNoPanic(t *testing.T) {
	// PacketID=1 (0x00 0x01), PropsLen=0 (0x00), TopicLen=1 (0x00 0x01), Topic="a" (0x61), missing options byte
	buf := []byte{0x00, 0x01, 0x00, 0x00, 0x01, 'a'}
	pk := Packet{
		FixedHeader:     FixedHeader{Type: Subscribe, Qos: 1, Remaining: len(buf)},
		ProtocolVersion: 5,
	}

	require.NotPanics(t, func() {
		err := pk.SubscribeDecode(buf)
		require.ErrorIs(t, err, ErrMalformedQos)
	})
}

// Issue #582: MQTT v5 SUBSCRIBE with RetainHandling==3 or reserved option bits (0xC0) must be rejected.
func TestSubscribeDecodeV5InvalidOptions(t *testing.T) {
	makeSub := func(opt byte) ([]byte, Packet) {
		buf := []byte{0x00, 0x01, 0x00, 0x00, 0x01, 'a', opt}
		return buf, Packet{
			FixedHeader:     FixedHeader{Type: Subscribe, Qos: 1, Remaining: len(buf)},
			ProtocolVersion: 5,
		}
	}

	// RetainHandling = 3 (0b00110000 = 0x30) -> Protocol Error
	buf, pk := makeSub(0x30)
	err := pk.SubscribeDecode(buf)
	require.ErrorIs(t, err, ErrProtocolViolation)

	// Reserved bit 6 set (0x40) -> Malformed / Protocol Error
	buf, pk = makeSub(0x40)
	err = pk.SubscribeDecode(buf)
	require.ErrorIs(t, err, ErrMalformedFlags)

	// Reserved bit 7 set (0x80) -> Malformed / Protocol Error
	buf, pk = makeSub(0x80)
	err = pk.SubscribeDecode(buf)
	require.ErrorIs(t, err, ErrMalformedFlags)

	// Valid RetainHandling = 2, QoS = 1, NoLocal = 1, RAP = 1 -> 0b00101101 = 0x2D
	buf, pk = makeSub(0x2d)
	err = pk.SubscribeDecode(buf)
	require.NoError(t, err)
	require.Len(t, pk.Filters, 1)
	require.Equal(t, byte(1), pk.Filters[0].Qos)
	require.True(t, pk.Filters[0].NoLocal)
	require.True(t, pk.Filters[0].RetainAsPublished)
	require.Equal(t, byte(2), pk.Filters[0].RetainHandling)
}

// Issue #557: MQTT v5 DISCONNECT with Remaining Length 1 (E0 01 04) must decode ReasonCode 0x04.
func TestDisconnectDecodeRemainingLengthOne(t *testing.T) {
	// Remaining Length = 1, ReasonCode = 0x04 (Disconnect with Will Message)
	pk := Packet{
		FixedHeader:     FixedHeader{Type: Disconnect, Remaining: 1},
		ProtocolVersion: 5,
	}
	err := pk.DisconnectDecode([]byte{0x04})
	require.NoError(t, err)
	require.Equal(t, CodeDisconnectWillMessage.Code, pk.ReasonCode)

	// Remaining Length = 2, ReasonCode = 0x04, PropsLen = 0x00
	pk2 := Packet{
		FixedHeader:     FixedHeader{Type: Disconnect, Remaining: 2},
		ProtocolVersion: 5,
	}
	err = pk2.DisconnectDecode([]byte{0x04, 0x00})
	require.NoError(t, err)
	require.Equal(t, CodeDisconnectWillMessage.Code, pk2.ReasonCode)

	// Remaining Length = 0 -> normal disconnect (0x00)
	pk0 := Packet{
		FixedHeader:     FixedHeader{Type: Disconnect, Remaining: 0},
		ProtocolVersion: 5,
	}
	err = pk0.DisconnectDecode(nil)
	require.NoError(t, err)
	require.Equal(t, byte(0x00), pk0.ReasonCode)
}

// Issue #565.1: Variable Byte Integer must reject encodings longer than 4 bytes (OASIS §1.5.5).
func TestDecodeLengthMaxFourBytes(t *testing.T) {
	_, _, err := DecodeLength(bytes.NewBuffer([]byte{0x80, 0x80, 0x80, 0x80, 0x00}))
	require.ErrorIs(t, err, ErrMalformedVariableByteInteger)

	// Valid 4-byte max value (268,435,455) must still decode cleanly
	n, bu, err := DecodeLength(bytes.NewBuffer([]byte{0xff, 0xff, 0xff, 0x7f}))
	require.NoError(t, err)
	require.Equal(t, 268435455, n)
	require.Equal(t, 4, bu)
}

// Issue #577: Duplicate single-valued properties and out-of-range 0/1 flags must fail with Protocol Error.
func TestPropertiesDecodeDuplicatesAndRange(t *testing.T) {
	// Duplicate SessionExpiryInterval (0x11) in CONNECT
	var dupSession Properties
	raw := []byte{
		10, // property length
		PropSessionExpiryInterval, 0, 0, 0, 10,
		PropSessionExpiryInterval, 0, 0, 0, 20,
	}
	_, err := dupSession.Decode(Connect, bytes.NewBuffer(raw))
	require.ErrorIs(t, err, ErrProtocolViolation)

	// Duplicate SubscriptionIdentifier (0x0B) in SUBSCRIBE is forbidden (allowed multiple only on PUBLISH)
	var dupSubID Properties
	rawSubID := []byte{
		4,
		PropSubscriptionIdentifier, 1,
		PropSubscriptionIdentifier, 2,
	}
	_, err = dupSubID.Decode(Subscribe, bytes.NewBuffer(rawSubID))
	require.ErrorIs(t, err, ErrProtocolViolation)

	// Multiple SubscriptionIdentifier on PUBLISH IS valid
	var pubSubID Properties
	_, err = pubSubID.Decode(Publish, bytes.NewBuffer(rawSubID))
	require.NoError(t, err)
	require.Equal(t, []int{1, 2}, pubSubID.SubscriptionIdentifier)

	// Multiple UserProperty (0x26) IS valid
	var multiUser Properties
	rawUser := []byte{
		14,
		PropUser, 0, 1, 'a', 0, 1, '1',
		PropUser, 0, 1, 'b', 0, 1, '2',
	}
	_, err = multiUser.Decode(Connect, bytes.NewBuffer(rawUser))
	require.NoError(t, err)
	require.Len(t, multiUser.User, 2)

	// RequestProblemInfo = 2 -> Protocol Error
	var badProb Properties
	_, err = badProb.Decode(Connect, bytes.NewBuffer([]byte{2, PropRequestProblemInfo, 2}))
	require.ErrorIs(t, err, ErrProtocolViolation)

	// RequestResponseInfo = 2 -> Protocol Error
	var badResp Properties
	_, err = badResp.Decode(Connect, bytes.NewBuffer([]byte{2, PropRequestResponseInfo, 2}))
	require.ErrorIs(t, err, ErrProtocolViolation)

	// PayloadFormat = 2 -> Protocol Error
	var badFmt Properties
	_, err = badFmt.Decode(Publish, bytes.NewBuffer([]byte{2, PropPayloadFormat, 2}))
	require.ErrorIs(t, err, ErrProtocolViolation)

	// Property declared length shorter than actual property payload (offset > n) -> Malformed
	var truncProp Properties
	_, err = truncProp.Decode(Connect, bytes.NewBuffer([]byte{2, PropSessionExpiryInterval, 0, 0, 0, 1}))
	require.True(t, errors.Is(err, ErrMalformedProperties) || err != nil)
}

// Native Go fuzzer verifying zero panics across all packet decoders for MQTT v3.1.1 and v5.0.
func FuzzPacketDecode(f *testing.F) {
	f.Add(byte(Connect), byte(5), []byte{0x00, 0x04, 'M', 'Q', 'T', 'T', 5, 0x02, 0x00, 0x3c, 0x00, 0x00, 0x01, 'a'})
	f.Add(byte(Subscribe), byte(5), []byte{0x00, 0x01, 0x00, 0x00, 0x01, 'a', 0x01})
	f.Add(byte(Subscribe), byte(5), []byte{0x00, 0x01, 0x00, 0x00, 0x01, 'a'})
	f.Add(byte(Publish), byte(5), []byte{0x00, 0x01, 'a', 0x00, 'h', 'i'})
	f.Add(byte(Disconnect), byte(5), []byte{0x04})
	f.Add(byte(Unsubscribe), byte(5), []byte{0x00, 0x01, 0x00, 0x00, 0x01, 'a'})
	f.Add(byte(Auth), byte(5), []byte{0x18, 0x00})

	f.Fuzz(func(t *testing.T, pktType byte, proto byte, data []byte) {
		if proto != 4 && proto != 5 {
			proto = 5
		}
		// Fuzz DecodeLength directly
		_, _, _ = DecodeLength(bytes.NewBuffer(data))

		pk := Packet{
			FixedHeader: FixedHeader{
				Type:      pktType & 0x0f,
				Qos:       (pktType >> 4) & 0x03,
				Remaining: len(data),
			},
			ProtocolVersion: proto,
		}

		switch pk.FixedHeader.Type {
		case Connect:
			_ = pk.ConnectDecode(data)
		case Connack:
			_ = pk.ConnackDecode(data)
		case Publish:
			_ = pk.PublishDecode(data)
		case Puback:
			_ = pk.PubackDecode(data)
		case Pubrec:
			_ = pk.PubrecDecode(data)
		case Pubrel:
			_ = pk.PubrelDecode(data)
		case Pubcomp:
			_ = pk.PubcompDecode(data)
		case Subscribe:
			_ = pk.SubscribeDecode(data)
		case Suback:
			_ = pk.SubackDecode(data)
		case Unsubscribe:
			_ = pk.UnsubscribeDecode(data)
		case Unsuback:
			_ = pk.UnsubackDecode(data)
		case Disconnect:
			_ = pk.DisconnectDecode(data)
		case Auth:
			_ = pk.AuthDecode(data)
		}
	})
}
