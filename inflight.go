// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2023 mochi-mqtt, mochi-co
// SPDX-FileContributor: mochi-co

package mqtt

import (
	"sort"
	"sync"
	"sync/atomic"

	"github.com/mochi-mqtt/server/v2/packets"
)

// Inflight is a map of InflightMessage keyed on packet id.
type Inflight struct {
	sync.RWMutex
	internal            map[uint16]packets.Packet // internal contains outbound server-initiated inflight packets
	inbound             map[uint16]packets.Packet // inbound contains client-initiated inflight packets (e.g. QoS 2 PUBREC)
	unsent              map[uint16]struct{}       // outbound packet IDs queued without an initial wire transmission
	receiveQuota        int32                     // remaining inbound qos quota for flow control
	sendQuota           int32                     // remaining outbound qos quota for flow control
	maximumReceiveQuota int32                     // maximum allowed receive quota
	maximumSendQuota    int32                     // maximum allowed send quota
}

// NewInflights returns a new instance of an Inflight packets map.
func NewInflights() *Inflight {
	return &Inflight{
		internal: map[uint16]packets.Packet{},
		inbound:  map[uint16]packets.Packet{},
		unsent:   map[uint16]struct{}{},
	}
}

// Set adds or updates an inflight packet by packet id.
func (i *Inflight) Set(m packets.Packet) bool {
	i.Lock()
	defer i.Unlock()

	_, ok := i.internal[m.PacketID]
	i.internal[m.PacketID] = m
	return !ok
}

// Get returns an inflight packet by packet id.
func (i *Inflight) Get(id uint16) (packets.Packet, bool) {
	i.RLock()
	defer i.RUnlock()

	if m, ok := i.internal[id]; ok {
		return m, true
	}

	return packets.Packet{}, false
}

// Len returns the size of the inflight messages map.
func (i *Inflight) Len() int {
	i.RLock()
	defer i.RUnlock()
	return len(i.internal) + len(i.inbound)
}

// Clone returns a new instance of Inflight with the same message data.
// This is used when transferring inflights from a taken-over session.
func (i *Inflight) Clone() *Inflight {
	c := NewInflights()
	i.RLock()
	defer i.RUnlock()
	for k, v := range i.internal {
		c.internal[k] = v
	}
	for k, v := range i.inbound {
		c.inbound[k] = v
	}
	for k := range i.unsent {
		c.unsent[k] = struct{}{}
	}
	return c
}

func (i *Inflight) setInbound(m packets.Packet) bool {
	i.Lock()
	defer i.Unlock()
	if i.inbound == nil {
		i.inbound = map[uint16]packets.Packet{}
	}
	_, ok := i.inbound[m.PacketID]
	i.inbound[m.PacketID] = m
	return !ok
}

func (i *Inflight) getInbound(id uint16) (packets.Packet, bool) {
	i.RLock()
	defer i.RUnlock()
	m, ok := i.inbound[id]
	return m, ok
}

func (i *Inflight) deleteInbound(id uint16) bool {
	i.Lock()
	defer i.Unlock()
	_, ok := i.inbound[id]
	delete(i.inbound, id)
	return ok
}

func (i *Inflight) getAllInbound() []packets.Packet {
	i.RLock()
	defer i.RUnlock()
	m := make([]packets.Packet, 0, len(i.inbound))
	for _, v := range i.inbound {
		m = append(m, v)
	}
	sort.Slice(m, func(a, b int) bool {
		return uint16(m[a].Created) < uint16(m[b].Created)
	})
	return m
}

func (i *Inflight) clearLocal() {
	i.Lock()
	defer i.Unlock()
	clear(i.internal)
	clear(i.inbound)
	clear(i.unsent)
}

// claimParked atomically claims a sendQuota slot for a specific parked (Expiry < 0)
// outbound packet and computes its active Expiry before transmission.
func (i *Inflight) claimParked(id uint16, maxMsgExpiry int64) (packets.Packet, bool) {
	i.Lock()
	defer i.Unlock()
	pk, ok := i.internal[id]
	if !ok || pk.Expiry >= 0 {
		return packets.Packet{}, false
	}
	if !i.tryDecreaseSendQuota() {
		return packets.Packet{}, false
	}
	pk.Expiry = 0
	if expiry := minimum(maxMsgExpiry, int64(pk.Properties.MessageExpiryInterval)); expiry > 0 {
		pk.Expiry = pk.Created + expiry
	}
	i.internal[id] = pk
	return pk, true
}

func (i *Inflight) markUnsent(id uint16) {
	i.Lock()
	defer i.Unlock()
	if i.unsent == nil {
		i.unsent = map[uint16]struct{}{}
	}
	i.unsent[id] = struct{}{}
}

func (i *Inflight) isUnsent(id uint16) bool {
	i.RLock()
	defer i.RUnlock()
	_, ok := i.unsent[id]
	return ok
}

func (i *Inflight) consumeUnsent(id uint16) bool {
	i.Lock()
	defer i.Unlock()
	_, ok := i.unsent[id]
	if ok {
		delete(i.unsent, id)
	}
	return ok
}

// tryDecreaseSendQuota atomically claims 1 unit of sendQuota without TOCTOU races.
// Returns true when maximumSendQuota == 0 (unlimited) or when quota was decremented.
func (i *Inflight) tryDecreaseSendQuota() bool {
	if atomic.LoadInt32(&i.maximumSendQuota) == 0 {
		return true
	}
	for {
		cur := atomic.LoadInt32(&i.sendQuota)
		if cur <= 0 {
			return false
		}
		if atomic.CompareAndSwapInt32(&i.sendQuota, cur, cur-1) {
			return true
		}
	}
}

// claimNextImmediate atomically claims a sendQuota slot and transitions the oldest
// parked (Expiry < 0) inflight packet to active (Expiry >= 0) under the Inflight lock,
// preventing duplicate claims or ReceiveMaximum overshoot across concurrent goroutines.
func (i *Inflight) claimNextImmediate(maxMsgExpiry int64) (packets.Packet, bool) {
	i.Lock()
	defer i.Unlock()

	var chosen packets.Packet
	found := false
	for _, v := range i.internal {
		if v.Expiry < 0 {
			if !found || uint16(v.Created) < uint16(chosen.Created) ||
				(uint16(v.Created) == uint16(chosen.Created) && v.PacketID < chosen.PacketID) {
				chosen = v
				found = true
			}
		}
	}
	if !found {
		return packets.Packet{}, false
	}

	if !i.tryDecreaseSendQuota() {
		return packets.Packet{}, false
	}

	chosen.Expiry = 0
	if expiry := minimum(maxMsgExpiry, int64(chosen.Properties.MessageExpiryInterval)); expiry > 0 {
		chosen.Expiry = chosen.Created + expiry
	}
	i.internal[chosen.PacketID] = chosen
	return chosen, true
}

// GetAll returns all the inflight messages.
func (i *Inflight) GetAll(immediate bool) []packets.Packet {
	i.RLock()
	defer i.RUnlock()

	m := []packets.Packet{}
	for _, v := range i.internal {
		if !immediate || (immediate && v.Expiry < 0) {
			m = append(m, v)
		}
	}

	sort.Slice(m, func(i, j int) bool {
		return uint16(m[i].Created) < uint16(m[j].Created)
	})

	return m
}

// NextImmediate returns the next inflight packet which is indicated to be sent immediately.
// This typically occurs when the quota has been exhausted, and we need to wait until new quota
// is free to continue sending.
func (i *Inflight) NextImmediate() (packets.Packet, bool) {
	m := i.GetAll(true)
	if len(m) > 0 {
		return m[0], true
	}

	return packets.Packet{}, false
}

// Delete removes an in-flight message from the map. Returns true if the message existed.
func (i *Inflight) Delete(id uint16) bool {
	i.Lock()
	defer i.Unlock()

	_, ok := i.internal[id]
	delete(i.internal, id)
	delete(i.unsent, id)

	return ok
}

// TakeRecieveQuota reduces the receive quota by 1.
func (i *Inflight) DecreaseReceiveQuota() {
	if atomic.LoadInt32(&i.receiveQuota) > 0 {
		atomic.AddInt32(&i.receiveQuota, -1)
	}
}

// TakeRecieveQuota increases the receive quota by 1.
func (i *Inflight) IncreaseReceiveQuota() {
	if atomic.LoadInt32(&i.receiveQuota) < atomic.LoadInt32(&i.maximumReceiveQuota) {
		atomic.AddInt32(&i.receiveQuota, 1)
	}
}

// ResetReceiveQuota resets the receive quota to the maximum allowed value.
func (i *Inflight) ResetReceiveQuota(n int32) {
	atomic.StoreInt32(&i.receiveQuota, n)
	atomic.StoreInt32(&i.maximumReceiveQuota, n)
}

// DecreaseSendQuota reduces the send quota by 1.
func (i *Inflight) DecreaseSendQuota() {
	if atomic.LoadInt32(&i.sendQuota) > 0 {
		atomic.AddInt32(&i.sendQuota, -1)
	}
}

// IncreaseSendQuota increases the send quota by 1.
func (i *Inflight) IncreaseSendQuota() {
	if atomic.LoadInt32(&i.sendQuota) < atomic.LoadInt32(&i.maximumSendQuota) {
		atomic.AddInt32(&i.sendQuota, 1)
	}
}

// ResetSendQuota resets the send quota to the maximum allowed value.
func (i *Inflight) ResetSendQuota(n int32) {
	atomic.StoreInt32(&i.sendQuota, n)
	atomic.StoreInt32(&i.maximumSendQuota, n)
}
