// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package contracts

import "context"

// LegacyAccessDelivery is one delivery attempt of a message from
// lfx-v2-fga-sync's fga-sync-events stream. The processor settles it with
// Ack or Term, or leaves it unsettled so the server redelivers it after its
// BackOff step. It never Naks: a Nak would redeliver at once, ahead of the
// BackOff schedule both services share.
type LegacyAccessDelivery interface {
	Subject() string
	Data() []byte
	// StreamSequence and NumDelivered are zero when the metadata is
	// unavailable.
	StreamSequence() uint64
	NumDelivered() uint64
	Ack() error
	Term() error
}

// LegacyAccessProcessor handles one delivery and settles it before
// returning. Deliveries are processed one at a time.
type LegacyAccessProcessor func(ctx context.Context, delivery LegacyAccessDelivery)
