// Package bridge exports interfaces implemented by reflect.Value so importers can invoke
// mutating or dispatching reflect.Value methods without directly importing reflect.
package bridge

import "reflect"

// Setter is implemented by reflect.Value.
type Setter interface {
	SetInt(int64)
}

// Dispatcher is implemented by reflect.Value.
type Dispatcher interface {
	MethodByName(string) reflect.Value
	Call([]reflect.Value) []reflect.Value
	CallSlice([]reflect.Value) []reflect.Value
}

// MakeSetter returns a reflect.Value boxed as Setter.
func MakeSetter(p *int) Setter {
	return reflect.ValueOf(p).Elem()
}

// MakeDispatcher returns a reflect.Value boxed as Dispatcher.
func MakeDispatcher(x any) Dispatcher {
	return reflect.ValueOf(x)
}
