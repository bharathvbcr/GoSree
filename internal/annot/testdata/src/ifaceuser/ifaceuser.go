package ifaceuser

import "iface"

func Use(l iface.Logger, e *iface.Entry) {
	l.Info(e)
}
