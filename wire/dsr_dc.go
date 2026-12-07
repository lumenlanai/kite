package wire

type DeliveredOn string

const (
	DeliveredOnRecord   DeliveredOn = "record"
	DeliveredOnResponse DeliveredOn = "response"
)

// Target delivery vocabulary; DC integrates it without redefining existing PTY receipts.
const (
	DeliveryAccepted  = "accepted"
	DeliveryWritten   = "written"
	DeliveryDelivered = "delivered"
	DeliveryFailed    = "failed"
	DeliveryUncertain = "uncertain"
)
