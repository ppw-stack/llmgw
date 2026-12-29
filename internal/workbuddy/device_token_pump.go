package workbuddy

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// deviceTokenCFPumpSource is a minimal N-API addon for macOS that drains the
// CoreFoundation main run loop (CFRunLoopRunInMode) so TuringShield's
// dispatch_sync calls onto the main queue complete inside a plain Node.js
// subprocess. It resolves N-API symbols dynamically via dlsym so no Node
// headers are required at compile time.
const deviceTokenCFPumpSource = `
#include <CoreFoundation/CoreFoundation.h>
#include <dlfcn.h>
#include <stddef.h>

typedef struct napi_env__* napi_env;
typedef struct napi_value__* napi_value;
typedef struct napi_callback_info__* napi_callback_info;
typedef napi_value (*napi_callback)(napi_env, napi_callback_info);

typedef int (*napi_create_function_fn)(napi_env, const char*, size_t, napi_callback, void*, napi_value*);
typedef int (*napi_set_named_property_fn)(napi_env, napi_value, const char*, napi_value);
typedef int (*napi_get_undefined_fn)(napi_env, napi_value*);

static napi_create_function_fn p_create_function = NULL;
static napi_set_named_property_fn p_set_named_property = NULL;
static napi_get_undefined_fn p_get_undefined = NULL;

static napi_value Pump(napi_env env, napi_callback_info info) {
    (void)info;
    CFRunLoopRunInMode(kCFRunLoopDefaultMode, 0.005, false);
    napi_value undef = NULL;
    if (p_get_undefined) {
        p_get_undefined(env, &undef);
    }
    return undef;
}

__attribute__((visibility("default")))
napi_value napi_register_module_v1(napi_env env, napi_value exports) {
    p_create_function = (napi_create_function_fn)dlsym(RTLD_DEFAULT, "napi_create_function");
    p_set_named_property = (napi_set_named_property_fn)dlsym(RTLD_DEFAULT, "napi_set_named_property");
    p_get_undefined = (napi_get_undefined_fn)dlsym(RTLD_DEFAULT, "napi_get_undefined");
    napi_value fn = NULL;
    if (p_create_function && p_create_function(env, "pump", 4, Pump, NULL, &fn) == 0 && p_set_named_property && fn) {
        p_set_named_property(env, exports, "pump", fn);
    }
    return exports;
}
`

// deviceTokenWinPumpSource is a minimal N-API addon for Windows / Wine that
// pumps the Win32 message queue without requiring Node headers or node.lib.
const deviceTokenWinPumpSource = `
#include <windows.h>
#include <stddef.h>
#include <stdint.h>

typedef struct napi_env__* napi_env;
typedef struct napi_value__* napi_value;
typedef struct napi_callback_info__* napi_callback_info;
typedef napi_value (*napi_callback)(napi_env, napi_callback_info);

typedef int (*napi_create_function_fn)(napi_env, const char*, size_t, napi_callback, void*, napi_value*);
typedef int (*napi_set_named_property_fn)(napi_env, napi_value, const char*, napi_value);
typedef int (*napi_get_undefined_fn)(napi_env, napi_value*);

static napi_create_function_fn p_create_function = NULL;
static napi_set_named_property_fn p_set_named_property = NULL;
static napi_get_undefined_fn p_get_undefined = NULL;

static void resolve_napi_from(HMODULE mod) {
    if (!mod) return;
    if (!p_create_function) {
        p_create_function = (napi_create_function_fn)(void*)GetProcAddress(mod, "napi_create_function");
    }
    if (!p_set_named_property) {
        p_set_named_property = (napi_set_named_property_fn)(void*)GetProcAddress(mod, "napi_set_named_property");
    }
    if (!p_get_undefined) {
        p_get_undefined = (napi_get_undefined_fn)(void*)GetProcAddress(mod, "napi_get_undefined");
    }
}

static void resolve_napi(void) {
    resolve_napi_from(GetModuleHandleW(NULL));
    if (!p_create_function) resolve_napi_from(GetModuleHandleW(L"node.dll"));
}

static napi_value Pump(napi_env env, napi_callback_info info) {
    MSG msg;
    int pumped = 0;
    (void)info;
    while (pumped < 256 && PeekMessageW(&msg, NULL, 0, 0, PM_REMOVE)) {
        TranslateMessage(&msg);
        DispatchMessageW(&msg);
        pumped++;
    }
    napi_value undef = NULL;
    if (p_get_undefined) p_get_undefined(env, &undef);
    return undef;
}

__declspec(dllexport)
napi_value napi_register_module_v1(napi_env env, napi_value exports) {
    napi_value fn = NULL;
    resolve_napi();
    if (p_create_function) p_create_function(env, "pump", 4, Pump, NULL, &fn);
    if (p_set_named_property && fn) p_set_named_property(env, exports, "pump", fn);
    return exports;
}
`

// compileDeviceTokenPumpTo compiles the platform run-loop pump addon into
// outPath. Returns (outPath, nil) on success, ("", nil) when no compiler is
// available (on Windows/Wine the pump is optional; on macOS clang is required),
// or ("", err) when staging/compilation/output fails.
func compileDeviceTokenPumpTo(ctx context.Context, tmpDir, outPath, hostOS, hostArch string, isWinBinary bool) (string, error) {
	srcName := "cfpump.c"
	src := deviceTokenCFPumpSource
	if isWinBinary {
		srcName = "winpump.c"
		src = deviceTokenWinPumpSource
	}
	srcPath := filepath.Join(tmpDir, srcName)
	stageOut := filepath.Join(tmpDir, "pump.node")
	if err := os.WriteFile(srcPath, []byte(src), 0o600); err != nil {
		return "", fmt.Errorf("write pump source in %s: %w", tmpDir, err)
	}
	type compilerAttempt struct {
		bin  string
		args []string
	}
	var attempts []compilerAttempt
	switch {
	case hostOS == "darwin" && !isWinBinary:
		if hostArch == "arm64" || hostArch == "amd64" {
			archFlag := hostArch
			if archFlag == "amd64" {
				archFlag = "x86_64"
			}
			attempts = append(attempts, compilerAttempt{
				bin: "clang",
				args: []string{
					"-arch", archFlag, "-bundle", "-undefined", "dynamic_lookup", "-O2",
					"-framework", "CoreFoundation", "-o", stageOut, srcPath,
				},
			})
		}
	case hostOS == "windows" && isWinBinary:
		attempts = append(attempts,
			compilerAttempt{bin: "cl", args: []string{"/nologo", "/O2", "/LD", "/DUNICODE", "/D_UNICODE", "/Fe:" + stageOut, srcPath, "user32.lib"}},
			compilerAttempt{bin: "clang-cl", args: []string{"/nologo", "/O2", "/LD", "/DUNICODE", "/D_UNICODE", "/Fe:" + stageOut, srcPath, "user32.lib"}},
		)
	case hostOS != "windows" && isWinBinary:
		attempts = append(attempts, compilerAttempt{
			bin:  "x86_64-w64-mingw32-gcc",
			args: []string{"-shared", "-O2", "-o", stageOut, srcPath},
		})
	}
	var lastErr error
	for _, a := range attempts {
		if _, err := exec.LookPath(a.bin); err != nil {
			continue
		}
		cmd := exec.CommandContext(ctx, a.bin, a.args...)
		if err := cmd.Run(); err != nil {
			lastErr = fmt.Errorf("compile pump with %s: %w", a.bin, err)
			continue
		}
		info, err := os.Stat(stageOut)
		if err != nil {
			lastErr = fmt.Errorf("stat compiled pump %s: %w", stageOut, err)
			continue
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			lastErr = fmt.Errorf("compiled pump %s is not a non-empty regular file", stageOut)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
			return "", fmt.Errorf("create pump output dir %s: %w", filepath.Dir(outPath), err)
		}
		if err := os.Rename(stageOut, outPath); err != nil {
			// Fallback copy when staging dir and outPath live on different mounts.
			data, rerr := os.ReadFile(stageOut)
			if rerr != nil {
				lastErr = fmt.Errorf("read compiled pump %s: %w", stageOut, rerr)
				continue
			}
			if werr := os.WriteFile(outPath, data, 0o755); werr != nil {
				lastErr = fmt.Errorf("write pump %s: %w", outPath, werr)
				continue
			}
		}
		return outPath, nil
	}
	return "", lastErr
}
