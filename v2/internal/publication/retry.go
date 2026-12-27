package publication

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

// Only an SMB F_SETLEASE acquisition can return this private error. In
// particular, a broken lease during a move must never restart an operation.
var (
	errSMBLease         = fmt.Errorf("%w: SMB F_SETLEASE: %w", ErrBusy, unix.EAGAIN)
	ErrLeaseInterrupted = errors.New("SMB lease wait interrupted")
	ErrLeaseExhausted   = fmt.Errorf("SMB lease retries exhausted: %w", errSMBLease)
)

const (
	leaseRetries    = 4
	firstLeaseDelay = time.Second
)

type LeaseEvent struct {
	Operation string
	Attempt   int
	Delay     time.Duration
	Err       error
}

// DirectoryID survives container restarts. Within a live operation also
// require the same mount, even when the same share has been mounted again.
type directoryPin struct {
	id    string
	mount uint64
}

func (pin *directoryPin) check(d *directory) error {
	current := directoryPin{d.id, d.mount}
	if pin.id != "" && *pin != current {
		return ErrMountChanged
	}
	*pin = current
	return nil
}

// Each attempt unwinds its file and directory defers before reporting or
// waiting. Callers acquire all leases before their first intent or mutation.
func (p Publisher) retryLease(ctx context.Context, operation string, run func(*directoryPin) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var pin directoryPin
	for attempt := 1; ; attempt++ {
		err := run(&pin)
		if err != errSMBLease || attempt > leaseRetries {
			if err == errSMBLease {
				err = ErrLeaseExhausted
			}
			if attempt > 1 && p.OnLease != nil {
				p.OnLease(ctx, LeaseEvent{Operation: operation, Attempt: attempt, Err: err})
			}
			return err
		}
		delay := firstLeaseDelay << (attempt - 1)
		if p.OnLease != nil {
			p.OnLease(ctx, LeaseEvent{Operation: operation, Attempt: attempt, Delay: delay, Err: err})
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
		if err := ctx.Err(); err != nil {
			stopped := errors.Join(ErrLeaseInterrupted, err)
			if p.OnLease != nil {
				p.OnLease(ctx, LeaseEvent{Operation: operation, Attempt: attempt, Err: stopped})
			}
			return stopped
		}
	}
}

func (p Publisher) withJournal(ctx context.Context, j Journal, operation string, run func(context.Context, *directory, Journal) (Journal, error)) (Journal, error) {
	result := j
	err := p.retryLease(ctx, operation, func(pin *directoryPin) error {
		d, err := p.lock(j)
		if err != nil {
			return err
		}
		defer d.close()
		if err := pin.check(d); err != nil {
			return err
		}
		result, err = run(ctx, d, j)
		return err
	})
	return result, err
}
