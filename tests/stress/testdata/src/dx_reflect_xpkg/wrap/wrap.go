package wrap

import "reflect"

type Setter interface {
	SetInt(int64)
}

func NewSetter(p *int) Setter {
	return reflect.ValueOf(p).Elem()
}

func NewAny(p *int) any {
	return reflect.ValueOf(p).Elem()
}
