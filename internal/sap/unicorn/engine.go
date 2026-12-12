package unicorn

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	queryPageSize    = 2
	queryTimeout     = 4
	controlCPUModel  = uint32(7 | 1<<26 | 1<<30)
	arm64CPUModelMax = uint32(3)
)

const (
	archARM64 = 2
	modeARM   = 0
	protAll   = 7

	RegX29 = 1
	RegLR  = 2
	RegSP  = 4
	RegX0  = 199
	RegX1  = 200
	RegX2  = 201
	RegX3  = 202
	RegX4  = 203
	RegX5  = 204
	RegX6  = 205
	RegX7  = 206
	RegX14 = 213
	RegX15 = 214
	RegX16 = 215
	RegV0  = 228
	RegPC  = 260
)

var (
	errTimeout      = errors.New("unicorn emulation timed out")
	errEngineClosed = errors.New("unicorn engine is closed")
)

const is64Bit = ^uintptr(0)>>32 != 0

type api struct {
	version    func(*uint32, *uint32) uint32
	open       func(int32, int32, *uintptr) int32
	close      func(uintptr) int32
	query      func(uintptr, int32, *uint64) int32
	ctl        func(uintptr, uint32, uint32) int32
	strerror   func(int32) string
	memMap     func(uintptr, uint64, uint64, uint32) int32
	memUnmap   func(uintptr, uint64, uint64) int32
	memRead    func(uintptr, uint64, unsafe.Pointer, uint64) int32
	memWrite   func(uintptr, uint64, unsafe.Pointer, uint64) int32
	regRead    func(uintptr, int32, unsafe.Pointer) int32
	regWrite   func(uintptr, int32, unsafe.Pointer) int32
	emuStart   func(uintptr, uint64, uint64, uint64, uint64) int32
	emuStop    func(uintptr) int32
	hookAdd    func(uintptr, *uintptr, int32, uintptr, uintptr, uint64, uint64) int32
	hookDel    func(uintptr, uintptr) int32
	fnQuery    uintptr
	fnMemMap   uintptr
	fnMemUnmap uintptr
	fnMemRead  uintptr
	fnMemWrite uintptr
	fnRegRead  uintptr
	fnRegWrite uintptr
	fnEmuStart uintptr
	fnEmuStop  uintptr
}

type Engine struct {
	memoryGuard *memoryGuard
	api         api
	handle      uintptr
	library     library
	hooks       hookState
	stateMu     sync.Mutex
	active      sync.WaitGroup
	closing     bool
	closeDone   chan struct{}
	closeErr    error
}

func New(ctx context.Context) (*Engine, error) {
	return newEngine(ctx, openLibrary)
}

func newEngine(ctx context.Context, loadLibrary func(context.Context) (library, error)) (*Engine, error) {
	if ctx == nil {
		return nil, errors.New("unicorn context is nil")
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("create Unicorn engine: %w", err)
	}

	library, err := loadLibrary(ctx)
	if err != nil {
		return nil, fmt.Errorf("load Unicorn: %w", err)
	}

	if err := ctx.Err(); err != nil {
		if library.handle != 0 && library.close != nil {
			_ = library.close()
		}

		return nil, fmt.Errorf("create Unicorn engine: %w", err)
	}

	engine := &Engine{
		library:   library,
		closeDone: make(chan struct{}),
	}
	engine.register(library.handle)

	var major, minor uint32

	engine.api.version(&major, &minor)

	if major != 2 || minor != 1 {
		_ = library.close()

		return nil, fmt.Errorf("unsupported Unicorn API version %d.%d", major, minor)
	}

	if err := engine.err(engine.api.open(archARM64, modeARM, &engine.handle)); err != nil {
		_ = library.close()

		return nil, fmt.Errorf("create arm64 emulator: %w", err)
	}

	// Select Unicorn's most capable ARM64 model. The compatibility layer handles
	// modern instructions that this Unicorn build does not implement.
	if err := engine.err(engine.api.ctl(engine.handle, controlCPUModel, arm64CPUModelMax)); err != nil {
		_ = engine.api.close(engine.handle)
		_ = library.close()

		return nil, fmt.Errorf("configure arm64 CPU model: %w", err)
	}

	if err := configureEngine(engine); err != nil {
		_ = engine.api.close(engine.handle)
		_ = library.close()

		return nil, err
	}

	// uc_open and CPU model selection leave initialization lazy. Force it here
	// so later memory/register operations cannot reset the shared timeout clock.
	if err := engineClock.initialize(ctx, func() error {
		var pageSize uint64

		return engine.err(engine.api.query(engine.handle, queryPageSize, &pageSize))
	}); err != nil {
		_ = engine.api.close(engine.handle)
		_ = library.close()

		return nil, fmt.Errorf("initialize arm64 emulator: %w", err)
	}

	runtime.SetFinalizer(engine, func(engine *Engine) {
		_ = engine.Close()
	})

	return engine, nil
}

func (e *Engine) register(handle uintptr) {
	purego.RegisterLibFunc(&e.api.version, handle, "uc_version")
	purego.RegisterLibFunc(&e.api.open, handle, "uc_open")
	purego.RegisterLibFunc(&e.api.close, handle, "uc_close")
	purego.RegisterLibFunc(&e.api.query, handle, "uc_query")
	// Darwin ARM64 passes C variadic arguments on the stack. Fill the six
	// remaining integer registers so purego places uc_ctl's value there.
	if (runtime.GOOS == "darwin" || runtime.GOOS == "ios") && runtime.GOARCH == "arm64" {
		var control func(uintptr, uint32, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uint32) int32

		purego.RegisterLibFunc(&control, handle, "uc_ctl")

		e.api.ctl = func(engine uintptr, command, value uint32) int32 {
			return control(engine, command, 0, 0, 0, 0, 0, 0, value)
		}
	} else {
		purego.RegisterLibFunc(&e.api.ctl, handle, "uc_ctl")
	}

	purego.RegisterLibFunc(&e.api.strerror, handle, "uc_strerror")
	purego.RegisterLibFunc(&e.api.memMap, handle, "uc_mem_map")
	purego.RegisterLibFunc(&e.api.memUnmap, handle, "uc_mem_unmap")
	purego.RegisterLibFunc(&e.api.memRead, handle, "uc_mem_read")
	purego.RegisterLibFunc(&e.api.memWrite, handle, "uc_mem_write")
	purego.RegisterLibFunc(&e.api.regRead, handle, "uc_reg_read")
	purego.RegisterLibFunc(&e.api.regWrite, handle, "uc_reg_write")
	purego.RegisterLibFunc(&e.api.emuStart, handle, "uc_emu_start")
	purego.RegisterLibFunc(&e.api.emuStop, handle, "uc_emu_stop")
	purego.RegisterLibFunc(&e.api.hookAdd, handle, "uc_hook_add")
	purego.RegisterLibFunc(&e.api.hookDel, handle, "uc_hook_del")

	if is64Bit {
		e.api.fnQuery = resolveSymbol(handle, "uc_query")
		e.api.fnMemMap = resolveSymbol(handle, "uc_mem_map")
		e.api.fnMemUnmap = resolveSymbol(handle, "uc_mem_unmap")
		e.api.fnMemRead = resolveSymbol(handle, "uc_mem_read")
		e.api.fnMemWrite = resolveSymbol(handle, "uc_mem_write")
		e.api.fnRegRead = resolveSymbol(handle, "uc_reg_read")
		e.api.fnRegWrite = resolveSymbol(handle, "uc_reg_write")
		e.api.fnEmuStart = resolveSymbol(handle, "uc_emu_start")
		e.api.fnEmuStop = resolveSymbol(handle, "uc_emu_stop")
	}
}

func (e *Engine) MemMap(address, size uint64) error {
	handle, err := e.beginOp()
	if err != nil {
		return err
	}

	defer e.active.Done()

	if e.api.fnMemMap != 0 {
		code, _, _ := purego.SyscallN(e.api.fnMemMap, handle, uintptr(address), uintptr(size), protAll)

		return e.err(int32(code))
	}

	return e.err(e.api.memMap(handle, address, size, protAll))
}

func (e *Engine) MemUnmap(address, size uint64) error {
	handle, err := e.beginOp()
	if err != nil {
		return err
	}

	defer e.active.Done()

	if e.api.fnMemUnmap != 0 {
		code, _, _ := purego.SyscallN(e.api.fnMemUnmap, handle, uintptr(address), uintptr(size))

		return e.err(int32(code))
	}

	return e.err(e.api.memUnmap(handle, address, size))
}

func (e *Engine) MemRead(address, size uint64) ([]byte, error) {
	handle, err := e.beginOp()
	if err != nil {
		return nil, err
	}
	defer e.active.Done()

	if err := e.checkMemory(address, size); err != nil {
		return nil, err
	}

	data := make([]byte, size)
	if len(data) == 0 {
		return data, nil
	}

	if e.api.fnMemRead != 0 {
		code, _, _ := purego.SyscallN(e.api.fnMemRead, handle, uintptr(address), uintptr(unsafe.Pointer(&data[0])), uintptr(size))
		runtime.KeepAlive(data)

		return data, e.err(int32(code))
	}

	err = e.err(e.api.memRead(handle, address, unsafe.Pointer(&data[0]), size))

	return data, err
}

func (e *Engine) MemReadInto(data []byte, address uint64) error {
	handle, err := e.beginOp()
	if err != nil {
		return err
	}
	defer e.active.Done()

	if len(data) == 0 {
		return nil
	}

	if err := e.checkMemory(address, uint64(len(data))); err != nil {
		return err
	}

	if e.api.fnMemRead != 0 {
		code, _, _ := purego.SyscallN(e.api.fnMemRead, handle, uintptr(address), uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)))
		runtime.KeepAlive(data)

		return e.err(int32(code))
	}

	return e.err(e.api.memRead(handle, address, unsafe.Pointer(&data[0]), uint64(len(data))))
}

func (e *Engine) MemWrite(address uint64, data []byte) error {
	handle, err := e.beginOp()
	if err != nil {
		return err
	}
	defer e.active.Done()

	if len(data) == 0 {
		return nil
	}

	if err := e.checkMemory(address, uint64(len(data))); err != nil {
		return err
	}

	if e.api.fnMemWrite != 0 {
		code, _, _ := purego.SyscallN(e.api.fnMemWrite, handle, uintptr(address), uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)))
		runtime.KeepAlive(data)

		return e.err(int32(code))
	}

	return e.err(e.api.memWrite(handle, address, unsafe.Pointer(&data[0]), uint64(len(data))))
}

func (e *Engine) RegRead(register int) (uint64, error) {
	handle, err := e.beginOp()
	if err != nil {
		return 0, err
	}
	defer e.active.Done()

	var value uint64

	if e.api.fnRegRead != 0 {
		code, _, _ := purego.SyscallN(e.api.fnRegRead, handle, uintptr(uint32(register)), uintptr(unsafe.Pointer(&value)))
		runtime.KeepAlive(&value)

		return value, e.err(int32(code))
	}

	err = e.err(e.api.regRead(handle, int32(register), unsafe.Pointer(&value)))

	return value, err
}

func (e *Engine) RegWrite(register int, value uint64) error {
	handle, err := e.beginOp()
	if err != nil {
		return err
	}

	defer e.active.Done()

	if e.api.fnRegWrite != 0 {
		code, _, _ := purego.SyscallN(e.api.fnRegWrite, handle, uintptr(uint32(register)), uintptr(unsafe.Pointer(&value)))
		runtime.KeepAlive(&value)

		return e.err(int32(code))
	}

	return e.err(e.api.regWrite(handle, int32(register), unsafe.Pointer(&value)))
}

func (e *Engine) RegRead128(register int) ([16]byte, error) {
	handle, err := e.beginOp()
	if err != nil {
		return [16]byte{}, err
	}
	defer e.active.Done()

	var value [16]byte

	if e.api.fnRegRead != 0 {
		code, _, _ := purego.SyscallN(e.api.fnRegRead, handle, uintptr(uint32(register)), uintptr(unsafe.Pointer(&value[0])))
		runtime.KeepAlive(&value)

		return value, e.err(int32(code))
	}

	err = e.err(e.api.regRead(handle, int32(register), unsafe.Pointer(&value[0])))

	return value, err
}

func (e *Engine) RegWrite128(register int, value [16]byte) error {
	handle, err := e.beginOp()
	if err != nil {
		return err
	}
	defer e.active.Done()

	if e.api.fnRegWrite != 0 {
		code, _, _ := purego.SyscallN(e.api.fnRegWrite, handle, uintptr(uint32(register)), uintptr(unsafe.Pointer(&value[0])))
		runtime.KeepAlive(&value)

		return e.err(int32(code))
	}

	return e.err(e.api.regWrite(handle, int32(register), unsafe.Pointer(&value[0])))
}

func (e *Engine) Start(begin, end uint64) error {
	handle, err := e.beginOp()
	if err != nil {
		return err
	}

	defer e.active.Done()

	if err := e.executionError(nil); err != nil {
		return err
	}

	doneEmulation := engineClock.beginEmulation()
	defer doneEmulation()

	if e.api.fnEmuStart != 0 {
		code, _, _ := purego.SyscallN(e.api.fnEmuStart, handle, uintptr(begin), uintptr(end), 0, 0)

		return e.executionError(e.err(int32(code)))
	}

	return e.executionError(e.err(e.api.emuStart(handle, begin, end, 0, 0)))
}

func (e *Engine) StartBounded(begin, end uint64, timeout time.Duration, instructionLimit uint64) error {
	if timeout <= 0 {
		return errors.New("unicorn timeout must be positive")
	}

	microseconds := uint64(timeout / time.Microsecond)
	if microseconds == 0 {
		microseconds = 1
	}

	handle, err := e.beginOp()
	if err != nil {
		return err
	}

	defer e.active.Done()

	if err := e.executionError(nil); err != nil {
		return err
	}

	doneEmulation := engineClock.beginEmulation()
	defer doneEmulation()

	var startCode int32

	if e.api.fnEmuStart != 0 {
		code, _, _ := purego.SyscallN(e.api.fnEmuStart, handle, uintptr(begin), uintptr(end), uintptr(microseconds), uintptr(instructionLimit))
		startCode = int32(code)
	} else {
		startCode = e.api.emuStart(handle, begin, end, microseconds, instructionLimit)
	}

	if err := e.executionError(e.err(startCode)); err != nil {
		return err
	}

	var (
		timedOut  uint64
		queryCode int32
	)

	if e.api.fnQuery != 0 {
		code, _, _ := purego.SyscallN(e.api.fnQuery, handle, queryTimeout, uintptr(unsafe.Pointer(&timedOut)))
		runtime.KeepAlive(&timedOut)

		queryCode = int32(code)
	} else {
		queryCode = e.api.query(handle, queryTimeout, &timedOut)
	}

	if err := e.err(queryCode); err != nil {
		return fmt.Errorf("query Unicorn timeout: %w", err)
	}

	if timedOut != 0 {
		return fmt.Errorf("%w after %s", errTimeout, timeout)
	}

	return nil
}

func (e *Engine) Stop() error {
	handle, err := e.beginOp()
	if err != nil {
		return err
	}

	defer e.active.Done()

	if e.api.fnEmuStop != 0 {
		code, _, _ := purego.SyscallN(e.api.fnEmuStop, handle)

		return e.err(int32(code))
	}

	return e.err(e.api.emuStop(handle))
}

func (e *Engine) Close() error {
	if e == nil {
		return nil
	}

	e.stateMu.Lock()
	if e.closing {
		done := e.closeDone
		e.stateMu.Unlock()
		<-done
		e.stateMu.Lock()
		err := e.closeErr
		e.stateMu.Unlock()

		return err
	}

	e.closing = true
	e.stateMu.Unlock()

	runtime.SetFinalizer(e, nil)
	e.active.Wait()
	e.clearCodeHooks()

	e.stateMu.Lock()
	handle := e.handle
	loadedLibrary := e.library
	e.handle = 0
	e.library = library{}
	e.stateMu.Unlock()

	var errs []error

	if handle != 0 {
		if err := e.err(e.api.close(handle)); err != nil {
			errs = append(errs, err)
		}
	}

	if loadedLibrary.handle != 0 {
		if err := loadedLibrary.close(); err != nil {
			errs = append(errs, err)
		}
	}

	closeErr := errors.Join(errs...)

	e.stateMu.Lock()
	e.closeErr = closeErr
	close(e.closeDone)
	e.stateMu.Unlock()

	return closeErr
}

func (e *Engine) beginOp() (uintptr, error) {
	if e == nil {
		return 0, errEngineClosed
	}

	e.stateMu.Lock()
	if e.closing || e.handle == 0 {
		e.stateMu.Unlock()

		return 0, errEngineClosed
	}

	e.active.Add(1)
	handle := e.handle
	e.stateMu.Unlock()

	return handle, nil
}

func (e *Engine) beginOperation() (uintptr, func(), error) {
	handle, err := e.beginOp()
	if err != nil {
		return 0, nil, err
	}

	return handle, e.active.Done, nil
}

func (e *Engine) err(code int32) error {
	if code == 0 {
		return nil
	}

	message := "unknown error"
	if description := e.api.strerror(code); description != "" {
		message = description
	}

	return fmt.Errorf("unicorn error %d: %s", code, message)
}
