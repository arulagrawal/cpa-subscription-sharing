//go:build cgo && (linux || darwin)

// Package abitest loads a built plugin library the way CPA's pluginhost does, so
// tests can drive it across the real C ABI.
package abitest

/*
#cgo linux LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>

typedef struct {
	void* ptr;
	size_t len;
} cliproxy_buffer;

typedef int (*cliproxy_host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_host_free_fn)(void*, size_t);

typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	cliproxy_host_call_fn call;
	cliproxy_host_free_fn free_buffer;
} cliproxy_host_api;

typedef int (*cliproxy_plugin_call_fn)(const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);

typedef struct {
	uint32_t abi_version;
	cliproxy_plugin_call_fn call;
	cliproxy_plugin_free_fn free_buffer;
	cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

typedef int (*cliproxy_plugin_init_fn)(const cliproxy_host_api*, cliproxy_plugin_api*);

extern int abitestHostCall(void*, char*, uint8_t*, size_t, cliproxy_buffer*);
extern void abitestHostFree(void*, size_t);

static cliproxy_host_api host_api;

static int load_plugin(const char* path, cliproxy_plugin_api* plugin, void** handle_out) {
	void* handle = dlopen(path, RTLD_NOW | RTLD_LOCAL);
	if (handle == NULL) return -1;
	void* init = dlsym(handle, "cliproxy_plugin_init");
	if (init == NULL) return -2;
	host_api.abi_version = 1;
	host_api.host_ctx = NULL;
	host_api.call = (cliproxy_host_call_fn)abitestHostCall;
	host_api.free_buffer = abitestHostFree;
	*handle_out = handle;
	return ((cliproxy_plugin_init_fn)init)(&host_api, plugin);
}

static int has_symbol(void* handle, const char* name) {
	return dlsym(handle, name) != NULL;
}

static int call_plugin(cliproxy_plugin_api* plugin, const char* method, const uint8_t* request, size_t len, cliproxy_buffer* response) {
	return plugin->call(method, request, len, response);
}

static void free_plugin(cliproxy_plugin_api* plugin, void* ptr, size_t len) {
	plugin->free_buffer(ptr, len);
}

static void shutdown_plugin(cliproxy_plugin_api* plugin) {
	plugin->shutdown();
}

static const char* last_dl_error(void) {
	return dlerror();
}
*/
import "C"

import (
	"fmt"
	"sync"
	"unsafe"
)

// HostFunc answers one plugin-to-host callback with a raw RPC envelope.
type HostFunc func(method string, payload []byte) []byte

var (
	hostMu sync.RWMutex
	host   HostFunc
)

//export abitestHostCall
func abitestHostCall(_ unsafe.Pointer, method *C.char, request *C.uint8_t, length C.size_t, response *C.cliproxy_buffer) C.int {
	hostMu.RLock()
	handler := host
	hostMu.RUnlock()
	response.ptr, response.len = nil, 0
	if handler == nil {
		return 1
	}
	out := handler(C.GoString(method), C.GoBytes(unsafe.Pointer(request), C.int(length)))
	response.ptr = C.CBytes(out)
	response.len = C.size_t(len(out))
	return 0
}

//export abitestHostFree
func abitestHostFree(ptr unsafe.Pointer, _ C.size_t) {
	C.free(ptr)
}

// Plugin is one loaded library.
type Plugin struct {
	api    C.cliproxy_plugin_api
	handle unsafe.Pointer
}

// Load dlopens path, checks the four ABI exports, and runs cliproxy_plugin_init.
func Load(path string, handler HostFunc) (*Plugin, error) {
	hostMu.Lock()
	host = handler
	hostMu.Unlock()
	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))
	p := &Plugin{}
	switch rc := C.load_plugin(cPath, &p.api, &p.handle); rc {
	case 0:
	case -1:
		return nil, fmt.Errorf("dlopen: %s", C.GoString(C.last_dl_error()))
	default:
		return nil, fmt.Errorf("cliproxy_plugin_init returned %d", int(rc))
	}
	for _, symbol := range []string{"cliproxyPluginCall", "cliproxyPluginFree", "cliproxyPluginShutdown"} {
		cName := C.CString(symbol)
		found := C.has_symbol(p.handle, cName) != 0
		C.free(unsafe.Pointer(cName))
		if !found {
			return nil, fmt.Errorf("missing export %s", symbol)
		}
	}
	if p.api.abi_version != 1 || p.api.call == nil || p.api.free_buffer == nil || p.api.shutdown == nil {
		return nil, fmt.Errorf("incomplete plugin api: abi %d", p.api.abi_version)
	}
	return p, nil
}

// Call sends one RPC and returns the plugin's envelope.
func (p *Plugin) Call(method string, payload []byte) ([]byte, error) {
	cMethod := C.CString(method)
	defer C.free(unsafe.Pointer(cMethod))
	var request *C.uint8_t
	if len(payload) > 0 {
		request = (*C.uint8_t)(C.CBytes(payload))
		defer C.free(unsafe.Pointer(request))
	}
	var response C.cliproxy_buffer
	rc := C.call_plugin(&p.api, cMethod, request, C.size_t(len(payload)), &response)
	if response.ptr == nil {
		return nil, fmt.Errorf("%s returned %d with no response", method, int(rc))
	}
	out := C.GoBytes(response.ptr, C.int(response.len))
	C.free_plugin(&p.api, response.ptr, response.len)
	return out, nil
}

// Shutdown calls the plugin's shutdown export.
func (p *Plugin) Shutdown() {
	C.shutdown_plugin(&p.api)
}
