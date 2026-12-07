package wire

const (
	DSRErrorDeliveryExpired = "delivery_expired"
)

func dsrDCErrors() []string { return []string{DSRErrorDeliveryExpired} }
