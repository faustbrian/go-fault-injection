package faultinject

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
)

var (
	// ErrDropped reports bytes intentionally consumed or discarded by a rule.
	ErrDropped = errors.New("faultinject: bytes dropped")
	// ErrStreamInterrupted reports a bounded partial stream operation.
	ErrStreamInterrupted = errors.New("faultinject: stream interrupted")
	// ErrConnectionReset reports an injected connection reset.
	ErrConnectionReset = errors.New("faultinject: connection reset")
	// ErrHalfClosed reports an injected half-close.
	ErrHalfClosed = errors.New("faultinject: connection half-closed")
	// ErrTemporaryNetwork reports an injected retryable network failure.
	ErrTemporaryNetwork = errors.New("faultinject: temporary network failure")
	// ErrPermanentNetwork reports an injected permanent network failure.
	ErrPermanentNetwork = errors.New("faultinject: permanent network failure")
)

// NetworkError classifies an injected network failure without changing the
// underlying adapter's organic error values. Obtain it from an adapter; Error
// requires an initialized non-nil value, while Timeout and Temporary only read
// the classification. It unwraps to the corresponding package sentinel.
type NetworkError struct {
	cause     error
	temporary bool
}

// Error returns the retained network sentinel message; uninitialized values panic.
func (e *NetworkError) Error() string { return e.cause.Error() }

// Unwrap exposes the retained sentinel for errors.Is; the zero value has no cause.
func (e *NetworkError) Unwrap() error { return e.cause }

// Timeout is false: injected temporary/permanent errors do not imply a deadline.
func (e *NetworkError) Timeout() bool { return false }

// Temporary reports the selected compatibility classification for net.Error.
func (e *NetworkError) Temporary() bool { return e.temporary }

// WrapReader wraps reader only when runtime is active. Byte faults are
// bounded by their configured limit, and duplicated data is retained in a
// bounded private buffer. A nil/zero Runtime returns the original reader; an
// expired/denied/disabled configured Runtime delegates without selecting faults.
// reader must honor io.Reader counts and intended concurrent use; the wrapper
// does not serialize delegated reads or add Close/optional-interface forwarding.
// Admission/delays use context.Background because Read has no context. Replay
// consumes fresh Runtime admission, discards queued bytes on refusal and retains
// the original decision attribution; see docs/adapters.md for phases/partials.
func WrapReader(reader io.Reader, runtime *Runtime, operation uint32) io.Reader {
	if !runtime.active() {
		return reader
	}
	return &injectedReader{reader: reader, runtime: runtime, operation: operation, boundary: BoundaryReader}
}

type injectedReader struct {
	reader            io.Reader
	runtime           *Runtime
	operation         uint32
	boundary          Boundary
	attempt           atomic.Uint64
	duplicateMu       sync.Mutex
	duplicate         []byte
	duplicateDecision Decision
}

func (reader *injectedReader) Read(buffer []byte) (int, error) {
	attempt := reader.attempt.Add(1)
	metadata := Metadata{Boundary: reader.boundary, Operation: reader.operation, Attempt: attempt}
	now, admitted := reader.runtime.admit(context.Background(), metadata)
	if !admitted {
		reader.duplicateMu.Lock()
		reader.duplicate = nil
		reader.duplicateDecision = Decision{}
		reader.duplicateMu.Unlock()
		return reader.reader.Read(buffer)
	}
	reader.duplicateMu.Lock()
	if len(reader.duplicate) != 0 {
		// Lock order is duplicateMu then Injector.mu. No path holds the selection
		// lock across a caller callback or delegated Read. Replays must commit
		// fresh admission before exposing saved bytes, even after Reset/Disable.
		reader.runtime.injector.mu.Lock()
		outcome := reader.runtime.commitAdmission()
		reader.runtime.injector.mu.Unlock()
		if outcome != AuditEvaluated {
			reader.duplicate = nil
			reader.duplicateDecision = Decision{}
			reader.duplicateMu.Unlock()
			reader.runtime.audit(metadata, outcome, Decision{}, now)
			return reader.reader.Read(buffer)
		}
		n := copy(buffer, reader.duplicate)
		reader.duplicate = reader.duplicate[n:]
		decision := reader.duplicateDecision
		if len(reader.duplicate) == 0 {
			reader.duplicate = nil
			reader.duplicateDecision = Decision{}
		}
		reader.duplicateMu.Unlock()
		reader.runtime.audit(metadata, AuditEvaluated, decision, now)
		return n, nil
	}
	reader.duplicateMu.Unlock()

	decision := reader.runtime.selectDecision(metadata, now)
	if err := ioPhaseError(decision.faults, PhaseBefore, reader.runtime.sleeper()); err != nil {
		return 0, err
	}
	readBuffer := boundedBuffer(buffer, decision.faults, true)
	if err := ioPhaseError(decision.faults, PhaseDuring, reader.runtime.sleeper()); err != nil {
		return 0, err
	}
	n, organicError := reader.reader.Read(readBuffer)
	n, injectedError := reader.transform(readBuffer[:n], decision)
	if injectedError != nil {
		return n, injectedError
	}
	if err := ioPhaseError(decision.faults, PhaseAfter, reader.runtime.sleeper()); err != nil {
		return n, err
	}
	return n, organicError
}

func (reader *injectedReader) transform(data []byte, decision Decision) (int, error) {
	n := len(data)
	for _, fault := range decision.faults {
		switch fault.Kind {
		case KindCorrupt:
			if fault.phase == PhaseAfter && n != 0 {
				data[0] ^= fault.mask
			}
		case KindReorder:
			if fault.phase == PhaseAfter && n != 0 {
				reverse(data[:min(n, fault.limit)])
			}
		case KindDrop:
			if fault.phase == PhaseAfter && n != 0 {
				return 0, ErrDropped
			}
		case KindDuplicate:
			if fault.phase == PhaseAfter && n != 0 {
				reader.duplicateMu.Lock()
				reader.duplicate = append(reader.duplicate[:0], data[:min(n, fault.limit)]...)
				reader.duplicateDecision = decision
				reader.duplicateMu.Unlock()
			}
		case KindInterrupt:
			if fault.phase == PhaseDuring && n != 0 {
				return n, ErrStreamInterrupted
			}
		case KindError, KindLatency, KindCancel, KindDeadline, KindPanic, KindTruncate, KindShortRead,
			KindShortWrite, KindTemporary, KindPermanent, KindReset, KindHalfClose:
			// Other kinds are applied before the read or as phase errors.
		}
	}
	return n, nil
}

// WrapWriter returns the original writer for a nil/zero Runtime; configured
// runtimes admit each operation before fault selection. Short/truncate faults
// bound delegation, while corruption/reordering copy the delegated input and
// modify only a bounded prefix, preserving caller data and the suffix. MaxBytes
// bounds fault limits, not the full caller buffer or its defensive copy.
// writer must honor io.Writer counts and intended concurrent use. No delegated
// write serialization, Close/optional-interface forwarding or cancellation is
// added; admission/delays use Background. After failures preserve the first count;
// duplication does not add replay bytes to that count. See docs/adapters.md.
func WrapWriter(writer io.Writer, runtime *Runtime, operation uint32) io.Writer {
	if !runtime.active() {
		return writer
	}
	return &injectedWriter{writer: writer, runtime: runtime, operation: operation, boundary: BoundaryWriter}
}

type injectedWriter struct {
	writer    io.Writer
	runtime   *Runtime
	operation uint32
	boundary  Boundary
	attempt   atomic.Uint64
}

func (writer *injectedWriter) Write(buffer []byte) (int, error) {
	attempt := writer.attempt.Add(1)
	decision := writer.runtime.Decide(context.Background(), Metadata{Boundary: writer.boundary, Operation: writer.operation, Attempt: attempt})
	if err := ioPhaseError(decision.faults, PhaseBefore, writer.runtime.sleeper()); err != nil {
		return 0, err
	}
	for _, fault := range decision.faults {
		if fault.Kind == KindDrop && fault.phase == PhaseDuring {
			return len(buffer), nil
		}
	}
	writeBuffer, transformed := transformWriteBuffer(buffer, decision.faults)
	if err := ioPhaseError(decision.faults, PhaseDuring, writer.runtime.sleeper()); err != nil {
		return 0, err
	}
	n, organicError := writer.writer.Write(writeBuffer)
	for _, fault := range decision.faults {
		switch fault.Kind {
		case KindInterrupt:
			if fault.phase == PhaseDuring {
				return n, ErrStreamInterrupted
			}
		case KindDuplicate:
			if fault.phase == PhaseAfter && n >= len(writeBuffer) {
				if _, err := writer.writer.Write(writeBuffer[:min(len(writeBuffer), fault.limit)]); err != nil {
					return n, err
				}
			}
		case KindError, KindLatency, KindCancel, KindDeadline, KindPanic, KindDrop, KindTruncate,
			KindReorder, KindCorrupt, KindShortRead, KindShortWrite, KindTemporary, KindPermanent,
			KindReset, KindHalfClose:
			// Other kinds are applied before the write or as phase errors.
		}
	}
	if err := ioPhaseError(decision.faults, PhaseAfter, writer.runtime.sleeper()); err != nil {
		return n, err
	}
	if organicError != nil {
		return n, organicError
	}
	if transformed && len(writeBuffer) < len(buffer) {
		return n, io.ErrShortWrite
	}
	return n, nil
}

func boundedBuffer(buffer []byte, faults []Fault, reader bool) []byte {
	limit := len(buffer)
	for _, fault := range faults {
		if fault.phase != PhaseDuring {
			continue
		}
		if (reader && (fault.Kind == KindShortRead || fault.Kind == KindTruncate || fault.Kind == KindInterrupt)) ||
			(!reader && (fault.Kind == KindShortWrite || fault.Kind == KindTruncate || fault.Kind == KindInterrupt)) {
			limit = min(limit, fault.limit)
		}
	}
	if reader {
		for _, fault := range faults {
			if fault.Kind == KindDuplicate && fault.phase == PhaseAfter {
				limit = min(limit, fault.limit)
			}
		}
	}
	return buffer[:limit]
}

func transformWriteBuffer(buffer []byte, faults []Fault) ([]byte, bool) {
	originalLength := len(buffer)
	buffer = boundedBuffer(buffer, faults, false)
	transformed := len(buffer) != originalLength
	copied := false
	for _, fault := range faults {
		if fault.phase != PhaseDuring || (fault.Kind != KindCorrupt && fault.Kind != KindReorder) {
			continue
		}
		// Copy the whole delegated buffer once so composed transforms preserve
		// both caller ownership and the untouched suffix. Prefix-only copies
		// would silently shorten writes (TestWriterComposesBoundedTransformsWithoutDiscardingSuffix).
		if !copied {
			buffer = append([]byte(nil), buffer...)
			copied = true
		}
		prefix := buffer[:min(len(buffer), fault.limit)]
		if fault.Kind == KindCorrupt && len(prefix) != 0 {
			prefix[0] ^= fault.mask
		} else if fault.Kind == KindReorder {
			reverse(prefix)
		}
		transformed = true
	}
	return buffer, transformed
}

func ioPhaseError(faults []Fault, phase Phase, sleeper Sleeper) error {
	return faultPhaseError(context.Background(), faults, phase, sleeper)
}

func faultPhaseError(ctx context.Context, faults []Fault, phase Phase, sleeper Sleeper) error {
	if err := applyImmediate(ctx, sleeper, faults, phase); err != nil {
		return err
	}
	for _, fault := range faults {
		if fault.phase != phase {
			continue
		}
		switch fault.Kind {
		case KindTemporary:
			return &NetworkError{cause: ErrTemporaryNetwork, temporary: true}
		case KindPermanent:
			return &NetworkError{cause: ErrPermanentNetwork}
		case KindReset:
			return ErrConnectionReset
		case KindHalfClose:
			return ErrHalfClosed
		case KindError, KindLatency, KindCancel, KindDeadline, KindPanic, KindDrop, KindTruncate,
			KindDuplicate, KindReorder, KindCorrupt, KindShortRead, KindShortWrite, KindInterrupt:
			// applyImmediate handled immediate kinds; the adapters apply data kinds.
		}
	}
	return nil
}

func reverse(buffer []byte) {
	for left := range len(buffer) / 2 {
		right := len(buffer) - 1 - left
		buffer[left], buffer[right] = buffer[right], buffer[left]
	}
}
