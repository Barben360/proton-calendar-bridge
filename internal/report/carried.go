package report

import "fmt"

// Carried is a panic that a goroutine recovered to raise it again on the one
// that waits for it, where pcb's guards are: its value and its own stack
// (debug.Stack()'s text taken in the recovering deferred call). The guards
// read both with Origin.
type Carried struct {
	Value any
	Stack []byte
}

// Error names the value's type alone: its text could carry data.
func (c *Carried) Error() string { return fmt.Sprintf("a goroutine panicked (%T)", c.Value) }

// Origin is the panic a guard recovered as v with stack: the one v carries,
// if any.
func Origin(v any, stack []byte) (value any, origin []byte) {
	if c, ok := v.(*Carried); ok {
		return c.Value, c.Stack
	}
	return v, stack
}
