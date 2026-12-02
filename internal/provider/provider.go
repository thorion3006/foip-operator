// Package provider defines how the controller talks to a failover IP routing provider.
package provider

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"
)

// Assignment is the provider's view of a failover address.
type Assignment struct {
	// ID is the provider's identifier of the failover address.
	ID int64
	// ServerID is the server the address is routed to, 0 when unrouted.
	ServerID int64
}

// TaskState is the state of an asynchronous provider task.
type TaskState string

const (
	TaskRunning  TaskState = "Running"
	TaskFinished TaskState = "Finished"
	TaskFailed   TaskState = "Failed"
)

// Provider routes failover addresses to servers.
type Provider interface {
	// Lookup returns the current assignment of addr.
	Lookup(ctx context.Context, addr netip.Addr) (Assignment, error)
	// Route starts routing the failover address id (of addr's family) to serverID and returns the task ID.
	Route(ctx context.Context, addr netip.Addr, id, serverID int64) (string, error)
	// Task returns the state of a task started by Route.
	Task(ctx context.Context, taskID string) (TaskState, string, error)
}

// ErrorClass groups provider errors by how the caller should react.
type ErrorClass string

const (
	ClassTransient   ErrorClass = "Transient"
	ClassRateLimited ErrorClass = "RateLimited"
	ClassAuth        ErrorClass = "Authentication"
	ClassInvalid     ErrorClass = "Invalid"
	ClassNotFound    ErrorClass = "NotFound"
)

// Error is a classified provider error. It never contains response bodies or credentials.
type Error struct {
	Class      ErrorClass
	StatusCode int
	RetryAfter time.Duration
	Message    string
}

func (e *Error) Error() string {
	if e.StatusCode != 0 {
		return fmt.Sprintf("%s (HTTP %d)", e.Message, e.StatusCode)
	}
	return e.Message
}

// ClassOf returns the class of err, or ClassTransient for unclassified errors.
func ClassOf(err error) ErrorClass {
	if pe, ok := errors.AsType[*Error](err); ok {
		return pe.Class
	}
	return ClassTransient
}

// RetryAfterOf returns the provider-requested retry delay, if any.
func RetryAfterOf(err error) time.Duration {
	if pe, ok := errors.AsType[*Error](err); ok {
		return pe.RetryAfter
	}
	return 0
}
