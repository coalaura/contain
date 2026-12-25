//go:build cgo

package openvmm

/*
#include "bridge.h"
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime/cgo"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/coalaura/contain/internal/vmrpc"
)

var running sync.Mutex

func ServeFuse(socket uintptr, path string, readonly bool) {
	directory := C.CString(path)
	defer C.free(unsafe.Pointer(directory))

	C.contain_fuse_serve(C.uintptr_t(socket), directory, C.bool(readonly))
}

func run(ctx context.Context, args []string, output io.Writer, rpcAddress string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	if !running.TryLock() {
		return errors.New("OpenVMM is already running in this process")
	}

	defer running.Unlock()

	for _, argument := range args {
		if strings.ContainsRune(argument, 0) {
			return errors.New("OpenVMM argument contains a NUL byte")
		}
	}

	arguments := make([]*C.char, len(args)+1)
	arguments[0] = C.CString("openvmm")

	for index, argument := range args {
		arguments[index+1] = C.CString(argument)
	}

	defer freeArguments(arguments)

	handle := C.contain_openvmm_new()
	defer C.contain_openvmm_free(handle)

	logHandle := cgo.NewHandle(output)
	defer logHandle.Delete()

	done := make(chan C.int32_t, 1)

	go func() {
		done <- C.contain_openvmm_run(handle, C.size_t(len(arguments)), &arguments[0], C.uintptr_t(logHandle))
	}()

	var code C.int32_t

	select {
	case code = <-done:
	case <-ctx.Done():
		timer := time.NewTimer(StopTimeout)
		defer timer.Stop()

		if rpcAddress != "" {
			err := teardownVM(rpcAddress)
			if err != nil {
				fmt.Fprintln(output, "OpenVMM RPC teardown:", err)
			}
		}

		C.contain_openvmm_stop(handle)

		select {
		case code = <-done:
		case <-timer.C:
			// Native threads cannot be forcibly stopped independently of Go.
			// Never release image locks or VM resources while they are alive.
			fmt.Fprintln(os.Stderr, "OpenVMM shutdown timed out; terminating the supervisor")
			os.Exit(1)
		}
	}

	if code != 0 {
		return &ExitError{Code: int(code)}
	}

	return ctx.Err()
}

//export contain_openvmm_log
func contain_openvmm_log(handle C.uintptr_t, data *C.uint8_t, length C.size_t) {
	output := cgo.Handle(handle).Value().(io.Writer)

	// io.Writer must not retain this slice; Rust owns it for this callback only.
	buffer := unsafe.Slice((*byte)(unsafe.Pointer(data)), int(length))
	output.Write(buffer)
}

// Stopping the RPC worker directly can deadlock on live device channels.
// TeardownVM drops them before joining the controller. Use a fresh connection
// because an interrupted request may have invalidated the original stream.
func teardownVM(address string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var dialer net.Dialer

	conn, err := dialer.DialContext(ctx, "unix", address)
	if err != nil {
		return err
	}

	client := vmrpc.New(conn)
	defer client.Close()

	return client.CallContext(ctx, "TeardownVM", nil)
}

func freeArguments(arguments []*C.char) {
	for _, argument := range arguments {
		C.free(unsafe.Pointer(argument))
	}
}
