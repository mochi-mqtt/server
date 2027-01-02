// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2027 mochi-mqtt contributors

package packets

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Issue #565 (parts 2 & 3): MQTT 3.1.1 CONNECT flag conformance
func TestConnectValidateWave2Conformance(t *testing.T) {
	// [MQTT-3.1.2-11] WillFlag=0 with non-zero WillQoS must be rejected on both v3.1.1 and v5.
	for _, protoVer := range []byte{4, 5} {
		pk := Packet{
			FixedHeader:     FixedHeader{Type: Connect},
			ProtocolVersion: protoVer,
			Connect: ConnectParams{
				ProtocolName:     []byte("MQTT"),
				Clean:            true,
				WillFlag:         false,
				WillQos:          1,
				ClientIdentifier: "c1_1",
				Keepalive:        60,
			},
		}
		require.Equal(t, ErrProtocolViolationQosOutOfRange, pk.ConnectValidate(), "proto=%d", protoVer)
	}

	// [v3.1.1 MQTT-3.1.2-22] UserNameFlag=0 with PasswordFlag=1 must be rejected on v3.1.1.
	pkV3 := Packet{
		FixedHeader:     FixedHeader{Type: Connect},
		ProtocolVersion: 4,
		Connect: ConnectParams{
			ProtocolName:     []byte("MQTT"),
			Clean:            true,
			UsernameFlag:     false,
			PasswordFlag:     true,
			Password:         []byte("secret"),
			ClientIdentifier: "c1_2",
			Keepalive:        60,
		},
	}
	require.Equal(t, ErrProtocolViolationFlagNoUsername, pkV3.ConnectValidate())

	// MQTT 5.0 explicitly allows PasswordFlag=1 without UserNameFlag=1.
	pkV5 := pkV3
	pkV5.ProtocolVersion = 5
	require.Equal(t, CodeSuccess, pkV5.ConnectValidate())

	// Existing contract preserved: PasswordFlag=1 with empty password still yields ErrProtocolViolationFlagNoPassword.
	pkEmptyPw := pkV3
	pkEmptyPw.Connect.Password = nil
	require.Equal(t, ErrProtocolViolationFlagNoPassword, pkEmptyPw.ConnectValidate())
}
