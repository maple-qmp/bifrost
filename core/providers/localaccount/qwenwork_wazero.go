package localaccount

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

const (
	qwenWorkWasmImportMod         = "./qoder_auth_wasm_bg.js"
	defaultQwenWorkWasmPathMac    = "/Applications/QwenWorkCN.app/Contents/Resources/qoder-auth-wasm/qoder_auth_wasm_bg.wasm"
	defaultQwenWorkClientVersion  = "2.5.2"
	defaultQwenWorkReleaseVersion = "2.5.2-26120904"
	defaultQwenWorkGatewayHost    = "gateway.qwenwork.cn"
	defaultQwenWorkBaseURL        = "https://" + defaultQwenWorkGatewayHost
	qwenWorkExpectedInferPath     = "/algo/api/v2/service/pro/sse/agent_chat_generation"

	minQwenWorkWasmBytes          = 8
	maxQwenWorkWasmBytes          = 8 << 20
	maxQwenWorkPoolSize           = schemas.MaxLocalAccountWasmPoolSize
	defaultQwenWorkAcquireTimeout = 5 * time.Second
	defaultQwenWorkRebuildTimeout = 5 * time.Second
	qwenWorkReloadCheckInterval   = 5 * time.Second
	maxASARHeaderBytes            = 1 << 20
)

// QwenWorkWasmState represents the readiness state of the QwenWork WASM signer.
type QwenWorkWasmState string

const (
	QwenWorkWasmReady       QwenWorkWasmState = "ready"
	QwenWorkWasmMissing     QwenWorkWasmState = "missing"
	QwenWorkWasmABIMismatch QwenWorkWasmState = "abi_mismatch"
	QwenWorkWasmError       QwenWorkWasmState = "error"
)

// QwenWorkWasmMeta describes a discovered WASM artifact on disk.
type QwenWorkWasmMeta struct {
	Path           string
	SHA256         string
	ByteSize       int64
	ModTime        time.Time
	ClientVersion  string
	ReleaseVersion string
	VersionSource  string
}

// QwenWorkWasmStatus summarizes the current WASM runtime status for diagnostics and UI.
type QwenWorkWasmStatus struct {
	Status              QwenWorkWasmState `json:"status"`
	Path                string            `json:"path,omitempty"`
	SHA256              string            `json:"sha256,omitempty"`
	ClientVersion       string            `json:"client_version,omitempty"`
	ReleaseVersion      string            `json:"release_version,omitempty"`
	VersionSource       string            `json:"version_source,omitempty"`
	PoolSize            int               `json:"pool_size,omitempty"`
	CompileMS           int64             `json:"compile_ms,omitempty"`
	Error               string            `json:"error,omitempty"`
	MissingImports      []string          `json:"missing_imports,omitempty"`
	UnexpectedImports   []string          `json:"unexpected_imports,omitempty"`
	MissingExports      []string          `json:"missing_exports,omitempty"`
	SignatureMismatches []string          `json:"signature_mismatches,omitempty"`
}

// QwenWorkABIError reports strict import/export ABI mismatches on a WASM module.
type QwenWorkABIError struct {
	MissingImports      []string
	UnexpectedImports   []string
	MissingExports      []string
	SignatureMismatches []string
}

func (e *QwenWorkABIError) Error() string {
	parts := make([]string, 0, 4)
	if len(e.MissingImports) > 0 {
		parts = append(parts, fmt.Sprintf("missing imports: %v", e.MissingImports))
	}
	if len(e.UnexpectedImports) > 0 {
		parts = append(parts, fmt.Sprintf("unexpected imports: %v", e.UnexpectedImports))
	}
	if len(e.MissingExports) > 0 {
		parts = append(parts, fmt.Sprintf("missing exports: %v", e.MissingExports))
	}
	if len(e.SignatureMismatches) > 0 {
		parts = append(parts, fmt.Sprintf("signature mismatches: %v", e.SignatureMismatches))
	}
	if len(parts) == 0 {
		return "qwenwork WASM ABI mismatch"
	}
	return "qwenwork WASM ABI mismatch (" + strings.Join(parts, "; ") + ")"
}

type wasmFuncSig struct {
	params  []api.ValueType
	results []api.ValueType
}

var (
	i32 = api.ValueTypeI32
	f64 = api.ValueTypeF64
)

var qwenWorkExpectedImports = map[string]wasmFuncSig{
	"__wbindgen_object_drop_ref":                         {[]api.ValueType{i32}, nil},
	"__wbg_set_08463b1df38a7e29":                         {[]api.ValueType{i32, i32, i32}, []api.ValueType{i32}},
	"__wbg_getRandomValues_d49329ff89a07af1":             {[]api.ValueType{i32, i32}, nil},
	"__wbg_crypto_38df2bab126b63dc":                      {[]api.ValueType{i32}, []api.ValueType{i32}},
	"__wbg_process_44c7a14e11e9f69e":                     {[]api.ValueType{i32}, []api.ValueType{i32}},
	"__wbg_versions_276b2795b1c6a219":                    {[]api.ValueType{i32}, []api.ValueType{i32}},
	"__wbg_node_84ea875411254db1":                        {[]api.ValueType{i32}, []api.ValueType{i32}},
	"__wbg_require_b4edbdcf3e2a1ef0":                     {nil, []api.ValueType{i32}},
	"__wbg_msCrypto_bd5a034af96bcba6":                    {[]api.ValueType{i32}, []api.ValueType{i32}},
	"__wbg_getRandomValues_c44a50d8cfdaebeb":             {[]api.ValueType{i32, i32}, nil},
	"__wbg_randomFillSync_6c25eac9869eb53c":              {[]api.ValueType{i32, i32}, nil},
	"__wbg_call_d578befcc3145dee":                        {[]api.ValueType{i32, i32, i32}, []api.ValueType{i32}},
	"__wbindgen_object_clone_ref":                        {[]api.ValueType{i32}, []api.ValueType{i32}},
	"__wbg_new_with_length_9cedd08484b73942":             {[]api.ValueType{i32}, []api.ValueType{i32}},
	"__wbg_length_0c32cb8543c8e4c8":                      {[]api.ValueType{i32}, []api.ValueType{i32}},
	"__wbg_prototypesetcall_3e05eb9545565046":            {[]api.ValueType{i32, i32, i32}, nil},
	"__wbg_subarray_0f98d3fb634508ad":                    {[]api.ValueType{i32, i32, i32}, []api.ValueType{i32}},
	"__wbg_new_99cabae501c0a8a0":                         {nil, []api.ValueType{i32}},
	"__wbg_now_88621c9c9a4f3ffc":                         {nil, []api.ValueType{f64}},
	"__wbg_static_accessor_GLOBAL_THIS_a1248013d790bf5f": {nil, []api.ValueType{i32}},
	"__wbg_static_accessor_SELF_24f78b6d23f286ea":        {nil, []api.ValueType{i32}},
	"__wbg_static_accessor_GLOBAL_f2e0f995a21329ff":      {nil, []api.ValueType{i32}},
	"__wbg_static_accessor_WINDOW_59fd959c540fe405":      {nil, []api.ValueType{i32}},
	"__wbg___wbindgen_throw_81fc77679af83bc6":            {[]api.ValueType{i32, i32}, nil},
	"__wbg_Error_2e59b1b37a9a34c3":                       {[]api.ValueType{i32, i32}, []api.ValueType{i32}},
	"__wbg___wbindgen_is_object_40c5a80572e8f9d3":        {[]api.ValueType{i32}, []api.ValueType{i32}},
	"__wbg___wbindgen_is_string_b29b5c5a8065ba1a":        {[]api.ValueType{i32}, []api.ValueType{i32}},
	"__wbg___wbindgen_is_function_49868bde5eb1e745":      {[]api.ValueType{i32}, []api.ValueType{i32}},
	"__wbg___wbindgen_is_undefined_c0cca72b82b86f4d":     {[]api.ValueType{i32}, []api.ValueType{i32}},
	"__wbindgen_cast_0000000000000001":                   {[]api.ValueType{i32, i32}, []api.ValueType{i32}},
	"__wbindgen_cast_0000000000000002":                   {[]api.ValueType{i32, i32}, []api.ValueType{i32}},
}

var qwenWorkRequiredExports = map[string]wasmFuncSig{
	"__wbindgen_add_to_stack_pointer":  {[]api.ValueType{i32}, []api.ValueType{i32}},
	"__wbindgen_export":                {[]api.ValueType{i32}, nil},
	"__wbindgen_export2":               {[]api.ValueType{i32, i32}, []api.ValueType{i32}},
	"__wbindgen_export3":               {[]api.ValueType{i32, i32, i32, i32}, []api.ValueType{i32}},
	"__wbindgen_export4":               {[]api.ValueType{i32, i32, i32}, nil},
	"generate_runtime_auth_fields":     {[]api.ValueType{i32, i32, i32}, nil},
	"qodercontext_new":                 {[]api.ValueType{i32, i32, i32, i32, i32, i32, i32, i32, i32}, nil},
	"__wbg_qodercontext_free":          {[]api.ValueType{i32, i32}, nil},
	"qodercontext_prepareInferRequest": {[]api.ValueType{i32, i32, i32, i32, i32, i32, i32, i32, i32, i32}, nil},
	"__wbg_requestresult_free":         {[]api.ValueType{i32, i32}, nil},
	"requestresult_headers":            {[]api.ValueType{i32}, []api.ValueType{i32}},
	"requestresult_headerCount":        {[]api.ValueType{i32}, []api.ValueType{i32}},
	"requestresult_url":                {[]api.ValueType{i32, i32}, nil},
	"requestresult_body":               {[]api.ValueType{i32, i32}, nil},
}

func validateQwenWorkABI(compiled wazero.CompiledModule) error {
	abiErr := &QwenWorkABIError{}
	seenImports := make(map[string]bool, len(qwenWorkExpectedImports))

	for _, fn := range compiled.ImportedFunctions() {
		modName, fnName, _ := fn.Import()
		qualified := modName + "::" + fnName
		if modName != qwenWorkWasmImportMod {
			abiErr.UnexpectedImports = append(abiErr.UnexpectedImports, qualified)
			continue
		}
		wantSig, ok := qwenWorkExpectedImports[fnName]
		if !ok {
			abiErr.UnexpectedImports = append(abiErr.UnexpectedImports, qualified)
			continue
		}
		seenImports[fnName] = true
		if !wasmSigEqual(fn.ParamTypes(), fn.ResultTypes(), wantSig) {
			abiErr.SignatureMismatches = append(abiErr.SignatureMismatches,
				fmt.Sprintf("import %s: got %s, want %s", qualified,
					formatWasmSig(fn.ParamTypes(), fn.ResultTypes()),
					formatWasmSig(wantSig.params, wantSig.results)))
		}
	}

	for name := range qwenWorkExpectedImports {
		if !seenImports[name] {
			abiErr.MissingImports = append(abiErr.MissingImports, qwenWorkWasmImportMod+"::"+name)
		}
	}

	mems := compiled.ExportedMemories()
	if _, ok := mems["memory"]; !ok {
		abiErr.MissingExports = append(abiErr.MissingExports, "memory")
	}

	exports := compiled.ExportedFunctions()
	for name, wantSig := range qwenWorkRequiredExports {
		fn, ok := exports[name]
		if !ok {
			abiErr.MissingExports = append(abiErr.MissingExports, name)
			continue
		}
		if !wasmSigEqual(fn.ParamTypes(), fn.ResultTypes(), wantSig) {
			abiErr.SignatureMismatches = append(abiErr.SignatureMismatches,
				fmt.Sprintf("export %s: got %s, want %s", name,
					formatWasmSig(fn.ParamTypes(), fn.ResultTypes()),
					formatWasmSig(wantSig.params, wantSig.results)))
		}
	}

	if len(abiErr.MissingImports) == 0 &&
		len(abiErr.UnexpectedImports) == 0 &&
		len(abiErr.MissingExports) == 0 &&
		len(abiErr.SignatureMismatches) == 0 {
		return nil
	}
	sort.Strings(abiErr.MissingImports)
	sort.Strings(abiErr.UnexpectedImports)
	sort.Strings(abiErr.MissingExports)
	sort.Strings(abiErr.SignatureMismatches)
	return abiErr
}

func wasmSigEqual(gotParams, gotResults []api.ValueType, want wasmFuncSig) bool {
	return bytes.Equal(gotParams, want.params) && bytes.Equal(gotResults, want.results)
}

func formatWasmSig(params, results []api.ValueType) string {
	fmtTypes := func(ts []api.ValueType) string {
		if len(ts) == 0 {
			return ""
		}
		parts := make([]string, len(ts))
		for idx, t := range ts {
			parts[idx] = api.ValueTypeName(t)
		}
		return strings.Join(parts, ",")
	}
	return fmt.Sprintf("(%s)->(%s)", fmtTypes(params), fmtTypes(results))
}

type qwenWorkWasmBusinessError struct {
	msg string
}

func (e *qwenWorkWasmBusinessError) Error() string {
	return "wasm error: " + e.msg
}

type qwenWasmUndefinedSentinel struct{}

var qwenWasmUndefined = &qwenWasmUndefinedSentinel{}

type qwenWasmJSError struct {
	msg string
}

func (e *qwenWasmJSError) Error() string { return e.msg }

type qwenWasmCrypto struct{}

type qwenWasmGlobal struct {
	crypto any
}

type qwenWasmByteArray struct {
	data []byte
}

type qwenWasmStateCtxKey struct{}

type qwenWasmCallState struct {
	heap *qwenWasmHeap
}

func qwenWasmStateFromCtx(ctx context.Context) *qwenWasmCallState {
	st, _ := ctx.Value(qwenWasmStateCtxKey{}).(*qwenWasmCallState)
	return st
}

// qwenWasmHeap mirrors wasm-bindgen's externref slab (0..1023 reserved, 1024..1027 static).
type qwenWasmHeap struct {
	objects   []any
	firstFree int
}

func newQwenWasmHeap() *qwenWasmHeap {
	objs := make([]any, 1028)
	objs[1024] = qwenWasmUndefined
	objs[1025] = nil
	objs[1026] = true
	objs[1027] = false
	return &qwenWasmHeap{
		objects:   objs,
		firstFree: 1028,
	}
}

func (h *qwenWasmHeap) get(idx uint32) any {
	if int(idx) >= len(h.objects) {
		return qwenWasmUndefined
	}
	return h.objects[idx]
}

func (h *qwenWasmHeap) push(val any) uint32 {
	if h.firstFree == len(h.objects) {
		h.objects = append(h.objects, len(h.objects)+1)
	}
	idx := h.firstFree
	next, ok := h.objects[idx].(int)
	if !ok {
		next = idx + 1
	}
	h.firstFree = next
	h.objects[idx] = val
	return uint32(idx)
}

func (h *qwenWasmHeap) drop(idx uint32) {
	if idx < 1028 || int(idx) >= len(h.objects) {
		return
	}
	if _, alreadyFree := h.objects[idx].(int); alreadyFree {
		return
	}
	h.objects[idx] = h.firstFree
	h.firstFree = int(idx)
}

func (h *qwenWasmHeap) take(idx uint32) any {
	v := h.get(idx)
	h.drop(idx)
	return v
}

func (h *qwenWasmHeap) activeCount() int {
	n := len(h.objects)
	if n <= 1028 {
		return 0
	}
	free := make([]bool, n)
	cur := h.firstFree
	steps := 0
	for cur >= 1028 && cur < n && steps < n {
		if free[cur] {
			break
		}
		free[cur] = true
		next, ok := h.objects[cur].(int)
		if !ok {
			break
		}
		cur = next
		steps++
	}
	active := 0
	for idx := 1028; idx < n; idx++ {
		if !free[idx] {
			active++
		}
	}
	return active
}

type qwenWorkWasmRuntime struct {
	rt          wazero.Runtime
	compiled    wazero.CompiledModule
	sha256Hex   string
	byteSize    int
	compileTime time.Duration
	instSeq     atomic.Uint64
}

func newQwenWorkWasmRuntimeFromBytes(ctx context.Context, wasmBytes []byte) (*qwenWorkWasmRuntime, error) {
	sum := sha256.Sum256(wasmBytes)
	rt := wazero.NewRuntime(ctx)

	start := time.Now()
	compiled, err := rt.CompileModule(ctx, wasmBytes)
	compileDur := time.Since(start)
	if err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("compile qwenwork wasm: %w", err)
	}

	if err := validateQwenWorkABI(compiled); err != nil {
		_ = compiled.Close(ctx)
		_ = rt.Close(ctx)
		return nil, err
	}

	if err := registerQwenWorkHostModule(ctx, rt); err != nil {
		_ = compiled.Close(ctx)
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("register qwenwork host module: %w", err)
	}

	return &qwenWorkWasmRuntime{
		rt:          rt,
		compiled:    compiled,
		sha256Hex:   hex.EncodeToString(sum[:]),
		byteSize:    len(wasmBytes),
		compileTime: compileDur,
	}, nil
}

func (r *qwenWorkWasmRuntime) Close(ctx context.Context) error {
	var err1, err2 error
	if r.compiled != nil {
		err1 = r.compiled.Close(ctx)
	}
	if r.rt != nil {
		err2 = r.rt.Close(ctx)
	}
	return errors.Join(err1, err2)
}

func (r *qwenWorkWasmRuntime) newInstance(ctx context.Context) (*qwenWorkWasmInstance, error) {
	seq := r.instSeq.Add(1)
	cfg := wazero.NewModuleConfig().WithName(fmt.Sprintf("qoder_auth_%d", seq))
	mod, err := r.rt.InstantiateModule(ctx, r.compiled, cfg)
	if err != nil {
		return nil, fmt.Errorf("instantiate qwenwork wasm: %w", err)
	}
	return &qwenWorkWasmInstance{
		mod:            mod,
		heap:           newQwenWasmHeap(),
		fnStackPtr:     mod.ExportedFunction("__wbindgen_add_to_stack_pointer"),
		fnAlloc:        mod.ExportedFunction("__wbindgen_export2"),
		fnFree:         mod.ExportedFunction("__wbindgen_export4"),
		fnGenAuth:      mod.ExportedFunction("generate_runtime_auth_fields"),
		fnCtxNew:       mod.ExportedFunction("qodercontext_new"),
		fnCtxFree:      mod.ExportedFunction("__wbg_qodercontext_free"),
		fnPrepareInfer: mod.ExportedFunction("qodercontext_prepareInferRequest"),
		fnResFree:      mod.ExportedFunction("__wbg_requestresult_free"),
		fnResHeaders:   mod.ExportedFunction("requestresult_headers"),
		fnResHdrCount:  mod.ExportedFunction("requestresult_headerCount"),
		fnResURL:       mod.ExportedFunction("requestresult_url"),
		fnResBody:      mod.ExportedFunction("requestresult_body"),
	}, nil
}

func registerQwenWorkHostModule(ctx context.Context, rt wazero.Runtime) error {
	readMemString := func(mod api.Module, ptr, length uint32) string {
		if length == 0 {
			return ""
		}
		b, ok := mod.Memory().Read(ptr, length)
		if !ok {
			panic(fmt.Sprintf("wasm memory read OOB ptr=%d len=%d", ptr, length))
		}
		return string(b)
	}
	guardErr := func(ctx context.Context, mod api.Module, st *qwenWasmCallState, err error) {
		if err == nil || st == nil {
			return
		}
		ref := st.heap.push(err)
		if fn := mod.ExportedFunction("__wbindgen_export"); fn != nil {
			_, _ = fn.Call(ctx, uint64(ref))
		}
	}

	b := rt.NewHostModuleBuilder(qwenWorkWasmImportMod)

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, _ api.Module, stack []uint64) {
		if st := qwenWasmStateFromCtx(ctx); st != nil {
			st.heap.drop(api.DecodeU32(stack[0]))
		}
	}), []api.ValueType{i32}, nil).Export("__wbindgen_object_drop_ref")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, _ api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		v := st.heap.get(api.DecodeU32(stack[0]))
		stack[0] = api.EncodeU32(st.heap.push(v))
	}), []api.ValueType{i32}, []api.ValueType{i32}).Export("__wbindgen_object_clone_ref")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, mod api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		ptr := api.DecodeU32(stack[0])
		length := api.DecodeU32(stack[1])
		raw, ok := mod.Memory().Read(ptr, length)
		if !ok {
			panic(fmt.Sprintf("cast_u8_slice OOB ptr=%d len=%d", ptr, length))
		}
		cp := make([]byte, len(raw))
		copy(cp, raw)
		stack[0] = api.EncodeU32(st.heap.push(&qwenWasmByteArray{data: cp}))
	}), []api.ValueType{i32, i32}, []api.ValueType{i32}).Export("__wbindgen_cast_0000000000000001")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, mod api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		s := readMemString(mod, api.DecodeU32(stack[0]), api.DecodeU32(stack[1]))
		stack[0] = api.EncodeU32(st.heap.push(s))
	}), []api.ValueType{i32, i32}, []api.ValueType{i32}).Export("__wbindgen_cast_0000000000000002")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, _ api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		stack[0] = api.EncodeU32(st.heap.push(make(map[string]string)))
	}), nil, []api.ValueType{i32}).Export("__wbg_new_99cabae501c0a8a0")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, _ api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		mapRef := api.DecodeU32(stack[0])
		keyRef := api.DecodeU32(stack[1])
		valRef := api.DecodeU32(stack[2])
		m, ok := st.heap.get(mapRef).(map[string]string)
		if ok {
			m[fmt.Sprint(st.heap.get(keyRef))] = fmt.Sprint(st.heap.get(valRef))
		}
		stack[0] = api.EncodeU32(st.heap.push(m))
	}), []api.ValueType{i32, i32, i32}, []api.ValueType{i32}).Export("__wbg_set_08463b1df38a7e29")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, mod api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		ptr := api.DecodeU32(stack[0])
		length := api.DecodeU32(stack[1])
		buf := make([]byte, length)
		if _, err := rand.Read(buf); err != nil {
			guardErr(ctx, mod, st, err)
			return
		}
		if !mod.Memory().Write(ptr, buf) {
			guardErr(ctx, mod, st, fmt.Errorf("getRandomValues OOB ptr=%d len=%d", ptr, length))
		}
	}), []api.ValueType{i32, i32}, nil).Export("__wbg_getRandomValues_d49329ff89a07af1")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, mod api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		arr, ok := st.heap.get(api.DecodeU32(stack[1])).(*qwenWasmByteArray)
		if !ok {
			guardErr(ctx, mod, st, errors.New("getRandomValues receiver not byte array"))
			return
		}
		if _, err := rand.Read(arr.data); err != nil {
			guardErr(ctx, mod, st, err)
		}
	}), []api.ValueType{i32, i32}, nil).Export("__wbg_getRandomValues_c44a50d8cfdaebeb")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, mod api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		val := st.heap.take(api.DecodeU32(stack[1]))
		arr, ok := val.(*qwenWasmByteArray)
		if !ok {
			guardErr(ctx, mod, st, errors.New("randomFillSync argument not byte array"))
			return
		}
		if _, err := rand.Read(arr.data); err != nil {
			guardErr(ctx, mod, st, err)
		}
	}), []api.ValueType{i32, i32}, nil).Export("__wbg_randomFillSync_6c25eac9869eb53c")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, _ api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		n := api.DecodeU32(stack[0])
		stack[0] = api.EncodeU32(st.heap.push(&qwenWasmByteArray{data: make([]byte, n)}))
	}), []api.ValueType{i32}, []api.ValueType{i32}).Export("__wbg_new_with_length_9cedd08484b73942")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, _ api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		if arr, ok := st.heap.get(api.DecodeU32(stack[0])).(*qwenWasmByteArray); ok {
			stack[0] = api.EncodeU32(uint32(len(arr.data)))
			return
		}
		if s, ok := st.heap.get(api.DecodeU32(stack[0])).(string); ok {
			stack[0] = api.EncodeU32(uint32(len(s)))
			return
		}
		stack[0] = 0
	}), []api.ValueType{i32}, []api.ValueType{i32}).Export("__wbg_length_0c32cb8543c8e4c8")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, _ api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		arr, ok := st.heap.get(api.DecodeU32(stack[0])).(*qwenWasmByteArray)
		begin := api.DecodeU32(stack[1])
		end := api.DecodeU32(stack[2])
		if !ok || begin > end || int(end) > len(arr.data) {
			stack[0] = api.EncodeU32(st.heap.push(&qwenWasmByteArray{}))
			return
		}
		stack[0] = api.EncodeU32(st.heap.push(&qwenWasmByteArray{data: arr.data[begin:end]}))
	}), []api.ValueType{i32, i32, i32}, []api.ValueType{i32}).Export("__wbg_subarray_0f98d3fb634508ad")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, mod api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		ptr := api.DecodeU32(stack[0])
		length := api.DecodeU32(stack[1])
		src, ok := st.heap.get(api.DecodeU32(stack[2])).(*qwenWasmByteArray)
		if !ok {
			return
		}
		n := int(length)
		if len(src.data) < n {
			n = len(src.data)
		}
		if n > 0 {
			_ = mod.Memory().Write(ptr, src.data[:n])
		}
	}), []api.ValueType{i32, i32, i32}, nil).Export("__wbg_prototypesetcall_3e05eb9545565046")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
		stack[0] = api.EncodeF64(float64(time.Now().UnixMilli()))
	}), nil, []api.ValueType{f64}).Export("__wbg_now_88621c9c9a4f3ffc")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, _ api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		stack[0] = api.EncodeU32(st.heap.push(&qwenWasmGlobal{crypto: &qwenWasmCrypto{}}))
	}), nil, []api.ValueType{i32}).Export("__wbg_static_accessor_GLOBAL_THIS_a1248013d790bf5f")

	for _, name := range []string{
		"__wbg_static_accessor_SELF_24f78b6d23f286ea",
		"__wbg_static_accessor_GLOBAL_f2e0f995a21329ff",
		"__wbg_static_accessor_WINDOW_59fd959c540fe405",
	} {
		b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
			stack[0] = 0
		}), nil, []api.ValueType{i32}).Export(name)
	}

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, _ api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		if g, ok := st.heap.get(api.DecodeU32(stack[0])).(*qwenWasmGlobal); ok && g.crypto != nil {
			stack[0] = api.EncodeU32(st.heap.push(g.crypto))
			return
		}
		stack[0] = 1024
	}), []api.ValueType{i32}, []api.ValueType{i32}).Export("__wbg_crypto_38df2bab126b63dc")

	for _, name := range []string{
		"__wbg_msCrypto_bd5a034af96bcba6",
		"__wbg_process_44c7a14e11e9f69e",
		"__wbg_versions_276b2795b1c6a219",
		"__wbg_node_84ea875411254db1",
	} {
		b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
			stack[0] = 1024
		}), []api.ValueType{i32}, []api.ValueType{i32}).Export(name)
	}

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, mod api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		guardErr(ctx, mod, st, errors.New("require unsupported in go wasm host"))
		stack[0] = 1024
	}), nil, []api.ValueType{i32}).Export("__wbg_require_b4edbdcf3e2a1ef0")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, mod api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		guardErr(ctx, mod, st, errors.New("js Function.call unsupported in go wasm host"))
		stack[0] = 1024
	}), []api.ValueType{i32, i32, i32}, []api.ValueType{i32}).Export("__wbg_call_d578befcc3145dee")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, mod api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		msg := readMemString(mod, api.DecodeU32(stack[0]), api.DecodeU32(stack[1]))
		stack[0] = api.EncodeU32(st.heap.push(&qwenWasmJSError{msg: msg}))
	}), []api.ValueType{i32, i32}, []api.ValueType{i32}).Export("__wbg_Error_2e59b1b37a9a34c3")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(_ context.Context, mod api.Module, stack []uint64) {
		msg := readMemString(mod, api.DecodeU32(stack[0]), api.DecodeU32(stack[1]))
		panic(&qwenWasmJSError{msg: msg})
	}), []api.ValueType{i32, i32}, nil).Export("__wbg___wbindgen_throw_81fc77679af83bc6")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, _ api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		v := st.heap.get(api.DecodeU32(stack[0]))
		isObj := v != nil && v != qwenWasmUndefined
		switch v.(type) {
		case string, bool:
			isObj = false
		}
		if isObj {
			stack[0] = 1
		} else {
			stack[0] = 0
		}
	}), []api.ValueType{i32}, []api.ValueType{i32}).Export("__wbg___wbindgen_is_object_40c5a80572e8f9d3")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, _ api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		if _, ok := st.heap.get(api.DecodeU32(stack[0])).(string); ok {
			stack[0] = 1
		} else {
			stack[0] = 0
		}
	}), []api.ValueType{i32}, []api.ValueType{i32}).Export("__wbg___wbindgen_is_string_b29b5c5a8065ba1a")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
		stack[0] = 0
	}), []api.ValueType{i32}, []api.ValueType{i32}).Export("__wbg___wbindgen_is_function_49868bde5eb1e745")

	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, _ api.Module, stack []uint64) {
		st := qwenWasmStateFromCtx(ctx)
		if st.heap.get(api.DecodeU32(stack[0])) == qwenWasmUndefined {
			stack[0] = 1
		} else {
			stack[0] = 0
		}
	}), []api.ValueType{i32}, []api.ValueType{i32}).Export("__wbg___wbindgen_is_undefined_c0cca72b82b86f4d")

	_, err := b.Instantiate(ctx)
	return err
}

// QwenWorkSignInput holds the account and payload inputs needed to sign one inference request.
type QwenWorkSignInput struct {
	UID            string
	Name           string
	Email          string
	AccessToken    string
	OrganizationID string
	MachineID      string
	CosyVersion    string
	Endpoint       string
	ModelKey       string
	Source         string
	Body           string
}

// QwenWorkSignResult holds the signed upstream URL, headers, and encoded body produced by WASM.
type QwenWorkSignResult struct {
	URL         string
	HeaderCount int32
	Headers     map[string]string
	Body        string
}

type qwenWorkWasmInstance struct {
	mod            api.Module
	heap           *qwenWasmHeap
	closed         atomic.Bool
	lastActiveHeap atomic.Int64

	fnStackPtr     api.Function
	fnAlloc        api.Function
	fnFree         api.Function
	fnGenAuth      api.Function
	fnCtxNew       api.Function
	fnCtxFree      api.Function
	fnPrepareInfer api.Function
	fnResFree      api.Function
	fnResHeaders   api.Function
	fnResHdrCount  api.Function
	fnResURL       api.Function
	fnResBody      api.Function
}

func (w *qwenWorkWasmInstance) Close(ctx context.Context) error {
	w.closed.Store(true)
	if w.mod == nil {
		return nil
	}
	return w.mod.Close(ctx)
}

func (w *qwenWorkWasmInstance) isClosed() bool {
	return w.closed.Load()
}

func (w *qwenWorkWasmInstance) withState(ctx context.Context) context.Context {
	return context.WithValue(ctx, qwenWasmStateCtxKey{}, &qwenWasmCallState{heap: w.heap})
}

func (w *qwenWorkWasmInstance) writeBytes(ctx context.Context, b []byte) (uint32, uint32, error) {
	res, err := w.fnAlloc.Call(ctx, uint64(len(b)), 1)
	if err != nil {
		return 0, 0, err
	}
	ptr := api.DecodeU32(res[0])
	if len(b) > 0 && !w.mod.Memory().Write(ptr, b) {
		return 0, 0, fmt.Errorf("wasm write OOB ptr=%d len=%d", ptr, len(b))
	}
	return ptr, uint32(len(b)), nil
}

func (w *qwenWorkWasmInstance) writeString(ctx context.Context, s string) (uint32, uint32, error) {
	return w.writeBytes(ctx, []byte(s))
}

func (w *qwenWorkWasmInstance) readStringAndFree(ctx context.Context, ptr, length uint32) (string, error) {
	if ptr == 0 {
		return "", nil
	}
	defer func() {
		_, _ = w.fnFree.Call(ctx, uint64(ptr), uint64(length), 1)
	}()
	if length == 0 {
		return "", nil
	}
	raw, ok := w.mod.Memory().Read(ptr, length)
	if !ok {
		return "", fmt.Errorf("wasm read OOB ptr=%d len=%d", ptr, length)
	}
	return string(raw), nil
}

func (w *qwenWorkWasmInstance) addToStack(ctx context.Context, delta int32) (uint32, error) {
	res, err := w.fnStackPtr.Call(ctx, uint64(int64(delta)))
	if err != nil {
		return 0, err
	}
	return api.DecodeU32(res[0]), nil
}

func (w *qwenWorkWasmInstance) readI32(offset uint32) (int32, error) {
	raw, ok := w.mod.Memory().Read(offset, 4)
	if !ok {
		return 0, fmt.Errorf("wasm readI32 OOB offset=%d", offset)
	}
	return int32(binary.LittleEndian.Uint32(raw)), nil
}

func (w *qwenWorkWasmInstance) PrepareInfer(ctx context.Context, in QwenWorkSignInput) (*QwenWorkSignResult, error) {
	cctx := w.withState(ctx)
	defer func() {
		w.lastActiveHeap.Store(int64(w.heap.activeCount()))
	}()

	userType := "personal"
	if in.OrganizationID != "" {
		userType = "enterprise"
	}
	userMap := map[string]any{
		"uid":                  in.UID,
		"aid":                  "",
		"name":                 in.Name,
		"email":                in.Email,
		"yx_uid":               "",
		"access_token":         in.AccessToken,
		"security_oauth_token": in.AccessToken,
		"refresh_token":        "",
		"organization_id":      in.OrganizationID,
		"organization_name":    "",
		"organization_tags":    []string{},
		"user_type":            userType,
		"data_policy_agreed":   false,
	}
	userJSON, err := json.Marshal(userMap)
	if err != nil {
		return nil, err
	}

	authOutJSON, err := w.callStringRet(cctx, w.fnGenAuth, string(userJSON))
	if err != nil {
		return nil, fmt.Errorf("generate_runtime_auth_fields: %w", err)
	}
	var material map[string]any
	if err := json.Unmarshal([]byte(authOutJSON), &material); err != nil {
		return nil, fmt.Errorf("unmarshal auth material: %w", err)
	}
	if _, ok := material["encrypt_user_info"].(string); !ok {
		return nil, errors.New("missing encrypt_user_info in WASM auth fields")
	}
	if _, ok := material["key"].(string); !ok {
		return nil, errors.New("missing key in WASM auth fields")
	}
	for k, v := range material {
		userMap[k] = v
	}
	fullUserJSON, err := json.Marshal(userMap)
	if err != nil {
		return nil, err
	}

	metaJSON, err := json.Marshal(map[string]string{
		"client_type":      "6",
		"business_product": "qoder_work",
		"business_type":    "agent",
		"scene":            "qwork",
	})
	if err != nil {
		return nil, err
	}

	cosyVersion := in.CosyVersion
	if cosyVersion == "" {
		cosyVersion = defaultQwenWorkClientVersion
	}
	ctxPtr, err := w.callNewContext(cctx, in.MachineID, cosyVersion, string(fullUserJSON), string(metaJSON))
	if err != nil {
		return nil, fmt.Errorf("qodercontext_new: %w", err)
	}
	defer func() {
		_, _ = w.fnCtxFree.Call(cctx, uint64(ctxPtr), 0)
	}()

	src := in.Source
	if src == "" {
		src = "system"
	}
	endpoint := in.Endpoint
	if endpoint == "" {
		endpoint = defaultQwenWorkBaseURL
	}

	resPtr, err := w.callPrepareInfer(cctx, ctxPtr, endpoint, in.Body, in.ModelKey, src)
	if err != nil {
		return nil, fmt.Errorf("qodercontext_prepareInferRequest: %w", err)
	}
	defer func() {
		_, _ = w.fnResFree.Call(cctx, uint64(resPtr), 0)
	}()

	urlStr, err := w.readResultString(cctx, w.fnResURL, resPtr)
	if err != nil {
		return nil, fmt.Errorf("requestresult_url: %w", err)
	}
	bodyStr, err := w.readResultString(cctx, w.fnResBody, resPtr)
	if err != nil {
		return nil, fmt.Errorf("requestresult_body: %w", err)
	}
	cntRes, err := w.fnResHdrCount.Call(cctx, uint64(resPtr))
	if err != nil {
		return nil, fmt.Errorf("requestresult_headerCount: %w", err)
	}
	hdrRes, err := w.fnResHeaders.Call(cctx, uint64(resPtr))
	if err != nil {
		return nil, fmt.Errorf("requestresult_headers: %w", err)
	}
	hdrObj := w.heap.take(api.DecodeU32(hdrRes[0]))
	headers := map[string]string{}
	if m, ok := hdrObj.(map[string]string); ok {
		headers = m
	}

	return &QwenWorkSignResult{
		URL:         urlStr,
		HeaderCount: int32(api.DecodeU32(cntRes[0])),
		Headers:     headers,
		Body:        bodyStr,
	}, nil
}

func (w *qwenWorkWasmInstance) prepareNewContextOnly(ctx context.Context, machineID, version, userInfo, meta string) (uint32, error) {
	return w.callNewContext(w.withState(ctx), machineID, version, userInfo, meta)
}

func (w *qwenWorkWasmInstance) callStringRet(ctx context.Context, fn api.Function, arg string) (string, error) {
	stack, err := w.addToStack(ctx, -16)
	if err != nil {
		return "", err
	}
	defer func() {
		_, _ = w.addToStack(ctx, 16)
	}()

	p, l, err := w.writeString(ctx, arg)
	if err != nil {
		return "", err
	}
	if _, err := fn.Call(ctx, uint64(stack), uint64(p), uint64(l)); err != nil {
		return "", err
	}
	r0, err := w.readI32(stack + 0)
	if err != nil {
		return "", err
	}
	r1, err := w.readI32(stack + 4)
	if err != nil {
		return "", err
	}
	r2, err := w.readI32(stack + 8)
	if err != nil {
		return "", err
	}
	r3, err := w.readI32(stack + 12)
	if err != nil {
		return "", err
	}
	if r3 != 0 {
		errObj := w.heap.take(uint32(r2))
		return "", &qwenWorkWasmBusinessError{msg: fmt.Sprint(errObj)}
	}
	return w.readStringAndFree(ctx, uint32(r0), uint32(r1))
}

func (w *qwenWorkWasmInstance) callNewContext(ctx context.Context, machineID, version, userInfo, meta string) (uint32, error) {
	stack, err := w.addToStack(ctx, -16)
	if err != nil {
		return 0, err
	}
	defer func() {
		_, _ = w.addToStack(ctx, 16)
	}()

	p1, l1, err := w.writeString(ctx, machineID)
	if err != nil {
		return 0, err
	}
	p2, l2, err := w.writeString(ctx, version)
	if err != nil {
		return 0, err
	}
	p3, l3, err := w.writeString(ctx, userInfo)
	if err != nil {
		return 0, err
	}
	p4, l4, err := w.writeString(ctx, meta)
	if err != nil {
		return 0, err
	}
	if _, err := w.fnCtxNew.Call(ctx, uint64(stack), uint64(p1), uint64(l1), uint64(p2), uint64(l2), uint64(p3), uint64(l3), uint64(p4), uint64(l4)); err != nil {
		return 0, err
	}
	return w.readPtrResult(stack)
}

func (w *qwenWorkWasmInstance) callPrepareInfer(ctx context.Context, ctxPtr uint32, endpoint, body, modelKey, source string) (uint32, error) {
	stack, err := w.addToStack(ctx, -16)
	if err != nil {
		return 0, err
	}
	defer func() {
		_, _ = w.addToStack(ctx, 16)
	}()

	p1, l1, err := w.writeString(ctx, endpoint)
	if err != nil {
		return 0, err
	}
	p2, l2, err := w.writeString(ctx, body)
	if err != nil {
		return 0, err
	}
	p3, l3, err := w.writeString(ctx, modelKey)
	if err != nil {
		return 0, err
	}
	p4, l4, err := w.writeString(ctx, source)
	if err != nil {
		return 0, err
	}
	if _, err := w.fnPrepareInfer.Call(ctx, uint64(stack), uint64(ctxPtr), uint64(p1), uint64(l1), uint64(p2), uint64(l2), uint64(p3), uint64(l3), uint64(p4), uint64(l4)); err != nil {
		return 0, err
	}
	return w.readPtrResult(stack)
}

func (w *qwenWorkWasmInstance) readPtrResult(stack uint32) (uint32, error) {
	ptr, err := w.readI32(stack + 0)
	if err != nil {
		return 0, err
	}
	errIdx, err := w.readI32(stack + 4)
	if err != nil {
		return 0, err
	}
	isErr, err := w.readI32(stack + 8)
	if err != nil {
		return 0, err
	}
	if isErr != 0 {
		errObj := w.heap.take(uint32(errIdx))
		return 0, &qwenWorkWasmBusinessError{msg: fmt.Sprint(errObj)}
	}
	return uint32(ptr), nil
}

func (w *qwenWorkWasmInstance) readResultString(ctx context.Context, fn api.Function, resPtr uint32) (string, error) {
	stack, err := w.addToStack(ctx, -16)
	if err != nil {
		return "", err
	}
	defer func() {
		_, _ = w.addToStack(ctx, 16)
	}()
	if _, err := fn.Call(ctx, uint64(stack), uint64(resPtr)); err != nil {
		return "", err
	}
	ptr, err := w.readI32(stack + 0)
	if err != nil {
		return "", err
	}
	length, err := w.readI32(stack + 4)
	if err != nil {
		return "", err
	}
	return w.readStringAndFree(ctx, uint32(ptr), uint32(length))
}

func defaultQwenWorkWasmPoolSize() int {
	n := runtime.GOMAXPROCS(0)
	if n > 8 {
		n = 8
	}
	if n < 1 {
		n = 1
	}
	return n
}

func normalizeQwenWorkPoolSize(size int) int {
	if size <= 0 {
		return defaultQwenWorkWasmPoolSize()
	}
	if size > maxQwenWorkPoolSize {
		return maxQwenWorkPoolSize
	}
	return size
}

type qwenWorkInstancePool struct {
	rt             *qwenWorkWasmRuntime
	slots          chan *qwenWorkWasmInstance
	size           int
	acquireTimeout time.Duration
	newInstFn      func(context.Context) (*qwenWorkWasmInstance, error)

	mu       sync.Mutex
	live     []*qwenWorkWasmInstance
	closed   bool
	closeCh  chan struct{}
	inFlight sync.WaitGroup
}

func newQwenWorkInstancePool(ctx context.Context, rt *qwenWorkWasmRuntime, size int) (*qwenWorkInstancePool, error) {
	size = normalizeQwenWorkPoolSize(size)
	p := &qwenWorkInstancePool{
		rt:             rt,
		slots:          make(chan *qwenWorkWasmInstance, size),
		size:           size,
		acquireTimeout: defaultQwenWorkAcquireTimeout,
		newInstFn:      rt.newInstance,
		live:           make([]*qwenWorkWasmInstance, 0, size),
		closeCh:        make(chan struct{}),
	}
	for idx := 0; idx < size; idx++ {
		inst, err := p.newInstFn(ctx)
		if err != nil {
			_ = p.Close(ctx)
			return nil, err
		}
		p.live = append(p.live, inst)
		p.slots <- inst
	}
	return p, nil
}

func (p *qwenWorkInstancePool) PrepareInfer(ctx context.Context, in QwenWorkSignInput) (*QwenWorkSignResult, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, errors.New("qwenwork WASM instance pool is closed")
	}
	p.inFlight.Add(1)
	p.mu.Unlock()
	defer p.inFlight.Done()

	inst, err := p.acquire(ctx)
	if err != nil {
		return nil, err
	}

	if inst == nil {
		inst, err = p.createTrackedInstance(ctx)
		if err != nil {
			// Preserve pool capacity without returning any closed instance.
			p.slots <- nil
			return nil, err
		}
	}

	res, callErr := p.invokeWithRecover(ctx, inst, in)
	if callErr != nil {
		// Structured wasm-bindgen Result::Err leaves linear memory and externref heap clean,
		// so reuse the instance instead of paying a full instance teardown and rebuild.
		var bizErr *qwenWorkWasmBusinessError
		if errors.As(callErr, &bizErr) {
			p.slots <- inst
			return nil, callErr
		}
		p.discardInstance(inst)
		rebuildCtx, cancel := context.WithTimeout(context.Background(), defaultQwenWorkRebuildTimeout)
		fresh, rebuildErr := p.createTrackedInstance(rebuildCtx)
		cancel()
		if rebuildErr == nil {
			p.slots <- fresh
		} else {
			// Never return the closed instance back to the pool; leave a nil slot token
			// so the next caller lazily attempts fresh instantiation.
			p.slots <- nil
		}
		return nil, callErr
	}

	p.slots <- inst
	return res, nil
}

func (p *qwenWorkInstancePool) acquire(ctx context.Context) (*qwenWorkWasmInstance, error) {
	timeout := p.acquireTimeout
	if timeout <= 0 {
		timeout = defaultQwenWorkAcquireTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case inst := <-p.slots:
		return inst, nil
	case <-p.closeCh:
		return nil, errors.New("qwenwork WASM instance pool is closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, fmt.Errorf("qwenwork WASM instance pool acquire timed out: %w", context.DeadlineExceeded)
	}
}

func (p *qwenWorkInstancePool) createTrackedInstance(ctx context.Context) (*qwenWorkWasmInstance, error) {
	p.mu.Lock()
	closed := p.closed
	newFn := p.newInstFn
	p.mu.Unlock()
	if closed {
		return nil, errors.New("qwenwork WASM instance pool is closed")
	}

	inst, err := newFn(ctx)
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = inst.Close(context.Background())
		return nil, errors.New("qwenwork WASM instance pool is closed")
	}
	p.live = append(p.live, inst)
	p.mu.Unlock()
	return inst, nil
}

func (p *qwenWorkInstancePool) discardInstance(inst *qwenWorkWasmInstance) {
	if inst == nil {
		return
	}
	p.mu.Lock()
	for idx, cur := range p.live {
		if cur == inst {
			p.live = append(p.live[:idx], p.live[idx+1:]...)
			break
		}
	}
	p.mu.Unlock()
	_ = inst.Close(context.Background())
}

func (p *qwenWorkInstancePool) invokeWithRecover(ctx context.Context, inst *qwenWorkWasmInstance, in QwenWorkSignInput) (res *QwenWorkSignResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("qwenwork WASM panic: %v", r)
		}
	}()
	return inst.PrepareInfer(ctx, in)
}

func (p *qwenWorkInstancePool) MaxActiveHeapObjects() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	maxActive := 0
	for _, inst := range p.live {
		if c := int(inst.lastActiveHeap.Load()); c > maxActive {
			maxActive = c
		}
	}
	return maxActive
}

func (p *qwenWorkInstancePool) Close(ctx context.Context) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	close(p.closeCh)
	p.mu.Unlock()

	p.inFlight.Wait()

	// Drain idle slots so no references linger in the channel.
	for drained := false; !drained; {
		select {
		case <-p.slots:
		default:
			drained = true
		}
	}

	p.mu.Lock()
	instances := p.live
	p.live = nil
	p.mu.Unlock()

	var errs []error
	for _, inst := range instances {
		if inst == nil {
			continue
		}
		if err := inst.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// QwenWorkSignerConfig configures WASM discovery, pool sizing, and URL validation.
type QwenWorkSignerConfig struct {
	WasmPath       string
	ClientVersion  string
	ReleaseVersion string
	PoolSize       int
	GatewayHost    string
	SkipDryRun     bool
}

// QwenWorkSigner manages a compiled WASM module, bounded instance pool, and hot reload checks.
type QwenWorkSigner struct {
	cfg        QwenWorkSignerConfig
	now        func() time.Time
	mu         sync.RWMutex
	rt         *qwenWorkWasmRuntime
	pool       *qwenWorkInstancePool
	meta       QwenWorkWasmMeta
	status     QwenWorkWasmStatus
	lastStatAt time.Time
}

// NewQwenWorkSigner discovers, validates, dry-runs, and pools the QwenWork WASM signer.
func NewQwenWorkSigner(ctx context.Context, cfg QwenWorkSignerConfig) (*QwenWorkSigner, error) {
	s := newQwenWorkSignerBase(cfg)
	rt, pool, meta, status, err := s.loadRuntime(ctx)
	s.status = status
	if err != nil {
		return nil, err
	}
	s.rt = rt
	s.pool = pool
	s.meta = meta
	s.lastStatAt = s.now()
	return s, nil
}

// newQwenWorkSignerBestEffort always returns a signer handle so management routes remain
// available when WASM is missing or ABI-mismatched, while inference fails closed.
func newQwenWorkSignerBestEffort(ctx context.Context, cfg QwenWorkSignerConfig) *QwenWorkSigner {
	s := newQwenWorkSignerBase(cfg)
	rt, pool, meta, status, err := s.loadRuntime(ctx)
	s.status = status
	s.lastStatAt = s.now()
	if err == nil {
		s.rt = rt
		s.pool = pool
		s.meta = meta
	}
	return s
}

func newQwenWorkSignerBase(cfg QwenWorkSignerConfig) *QwenWorkSigner {
	if cfg.GatewayHost == "" {
		cfg.GatewayHost = defaultQwenWorkGatewayHost
	}
	cfg.PoolSize = normalizeQwenWorkPoolSize(cfg.PoolSize)
	return &QwenWorkSigner{
		cfg: cfg,
		now: time.Now,
	}
}

// CheckQwenWorkWasm performs a one-shot discovery, ABI preflight, and dry-run check without
// mutating any active signer pool.
func CheckQwenWorkWasm(ctx context.Context, cfg QwenWorkSignerConfig) QwenWorkWasmStatus {
	if cfg.GatewayHost == "" {
		cfg.GatewayHost = defaultQwenWorkGatewayHost
	}
	cfg.PoolSize = 1
	s := &QwenWorkSigner{cfg: cfg, now: time.Now}
	rt, pool, _, status, err := s.loadRuntime(ctx)
	if pool != nil {
		_ = pool.Close(ctx)
	}
	if rt != nil {
		_ = rt.Close(ctx)
	}
	if err != nil && status.Status == "" {
		status.Status = QwenWorkWasmError
		status.Error = err.Error()
	}
	return status
}

func (s *QwenWorkSigner) loadRuntime(ctx context.Context) (*qwenWorkWasmRuntime, *qwenWorkInstancePool, QwenWorkWasmMeta, QwenWorkWasmStatus, error) {
	meta, err := DiscoverQwenWorkWasm(s.cfg.WasmPath, s.cfg.ClientVersion, s.cfg.ReleaseVersion)
	if err != nil {
		state := QwenWorkWasmError
		if errors.Is(err, os.ErrNotExist) {
			state = QwenWorkWasmMissing
		}
		return nil, nil, QwenWorkWasmMeta{}, QwenWorkWasmStatus{
			Status: state,
			Path:   s.cfg.WasmPath,
			Error:  err.Error(),
		}, err
	}

	wasmBytes, err := readBoundedWasmFile(meta.Path)
	if err != nil {
		return nil, nil, *meta, QwenWorkWasmStatus{
			Status:         QwenWorkWasmError,
			Path:           meta.Path,
			SHA256:         meta.SHA256,
			ClientVersion:  meta.ClientVersion,
			ReleaseVersion: meta.ReleaseVersion,
			VersionSource:  meta.VersionSource,
			Error:          err.Error(),
		}, err
	}

	rt, err := newQwenWorkWasmRuntimeFromBytes(ctx, wasmBytes)
	if err != nil {
		status := QwenWorkWasmStatus{
			Status:         QwenWorkWasmError,
			Path:           meta.Path,
			SHA256:         meta.SHA256,
			ClientVersion:  meta.ClientVersion,
			ReleaseVersion: meta.ReleaseVersion,
			VersionSource:  meta.VersionSource,
			Error:          err.Error(),
		}
		var abiErr *QwenWorkABIError
		if errors.As(err, &abiErr) {
			status.Status = QwenWorkWasmABIMismatch
			status.MissingImports = abiErr.MissingImports
			status.UnexpectedImports = abiErr.UnexpectedImports
			status.MissingExports = abiErr.MissingExports
			status.SignatureMismatches = abiErr.SignatureMismatches
		}
		return nil, nil, *meta, status, err
	}

	pool, err := newQwenWorkInstancePool(ctx, rt, s.cfg.PoolSize)
	if err != nil {
		_ = rt.Close(ctx)
		return nil, nil, *meta, QwenWorkWasmStatus{
			Status:         QwenWorkWasmError,
			Path:           meta.Path,
			SHA256:         meta.SHA256,
			ClientVersion:  meta.ClientVersion,
			ReleaseVersion: meta.ReleaseVersion,
			VersionSource:  meta.VersionSource,
			Error:          err.Error(),
		}, err
	}

	if !s.cfg.SkipDryRun {
		dryIn := QwenWorkSignInput{
			UID:         "dry-run-uid",
			Name:        "dry-run",
			Email:       "dry-run@example.invalid",
			AccessToken: "dry-run-token",
			MachineID:   "00000000-0000-4000-8000-000000000000",
			CosyVersion: meta.ClientVersion,
			Endpoint:    qwenWorkBaseURL(s.cfg.GatewayHost),
			ModelKey:    "qwork-auto",
			Source:      "system",
			Body:        "{}",
		}
		dryRes, dryErr := pool.PrepareInfer(ctx, dryIn)
		if dryErr == nil {
			dryErr = validateQwenWorkSignedURL(dryRes.URL, s.cfg.GatewayHost)
		}
		if dryErr == nil && (len(dryRes.Headers) == 0 || dryRes.Body == "") {
			dryErr = errors.New("qwenwork WASM dry-run returned empty headers or body")
		}
		if dryErr != nil {
			_ = pool.Close(ctx)
			_ = rt.Close(ctx)
			return nil, nil, *meta, QwenWorkWasmStatus{
				Status:         QwenWorkWasmError,
				Path:           meta.Path,
				SHA256:         meta.SHA256,
				ClientVersion:  meta.ClientVersion,
				ReleaseVersion: meta.ReleaseVersion,
				VersionSource:  meta.VersionSource,
				Error:          dryErr.Error(),
			}, dryErr
		}
	}

	status := QwenWorkWasmStatus{
		Status:         QwenWorkWasmReady,
		Path:           meta.Path,
		SHA256:         meta.SHA256,
		ClientVersion:  meta.ClientVersion,
		ReleaseVersion: meta.ReleaseVersion,
		VersionSource:  meta.VersionSource,
		PoolSize:       pool.size,
		CompileMS:      rt.compileTime.Milliseconds(),
	}
	return rt, pool, *meta, status, nil
}

// PrepareInfer borrows a WASM instance from the pool, signs the request, and validates the output URL.
func (s *QwenWorkSigner) PrepareInfer(ctx context.Context, in QwenWorkSignInput) (*QwenWorkSignResult, error) {
	s.mu.RLock()
	pool := s.pool
	gatewayHost := s.cfg.GatewayHost
	clientVersion := s.meta.ClientVersion
	s.mu.RUnlock()

	if pool == nil {
		return nil, errors.New("qwenwork WASM signer is not initialized")
	}
	if in.CosyVersion == "" {
		in.CosyVersion = clientVersion
	}
	if in.Endpoint == "" {
		in.Endpoint = qwenWorkBaseURL(gatewayHost)
	}
	res, err := pool.PrepareInfer(ctx, in)
	if err != nil {
		return nil, err
	}
	if err := validateQwenWorkSignedURL(res.URL, gatewayHost); err != nil {
		return nil, err
	}
	return res, nil
}

// Status returns a copy of the signer's latest readiness status.
func (s *QwenWorkSigner) Status() QwenWorkWasmStatus {
	s.mu.RLock()
	st := s.status
	s.mu.RUnlock()
	return st
}

// Versions returns the active client and release versions, falling back to configured or default values.
func (s *QwenWorkSigner) Versions() (string, string) {
	s.mu.RLock()
	clientVer := s.meta.ClientVersion
	releaseVer := s.meta.ReleaseVersion
	cfgClient := s.cfg.ClientVersion
	cfgRelease := s.cfg.ReleaseVersion
	s.mu.RUnlock()
	if clientVer == "" {
		clientVer = strings.TrimSpace(cfgClient)
	}
	if clientVer == "" {
		clientVer = defaultQwenWorkClientVersion
	}
	if releaseVer == "" {
		releaseVer = strings.TrimSpace(cfgRelease)
	}
	if releaseVer == "" {
		releaseVer = defaultQwenWorkReleaseVersion
	}
	return clientVer, releaseVer
}

// MaybeReload checks (throttled to 5s) whether the underlying WASM file changed on disk,
// hot-swapping the pool on success or preserving the existing healthy pool on error.
func (s *QwenWorkSigner) MaybeReload(ctx context.Context) {
	now := s.now()
	s.mu.Lock()
	if now.Sub(s.lastStatAt) < qwenWorkReloadCheckInterval {
		s.mu.Unlock()
		return
	}
	s.lastStatAt = now
	curMeta := s.meta
	hasPool := s.pool != nil
	s.mu.Unlock()

	if hasPool && curMeta.Path != "" {
		info, err := os.Stat(curMeta.Path)
		if err != nil {
			return
		}
		if info.Size() == curMeta.ByteSize && info.ModTime().Equal(curMeta.ModTime) {
			return
		}
	}

	_ = s.Reload(ctx)
}

// Reload forces discovery, compilation, ABI validation, and dry-run for the WASM signer.
func (s *QwenWorkSigner) Reload(ctx context.Context) QwenWorkWasmStatus {
	newRT, newPool, newMeta, newStatus, err := s.loadRuntime(ctx)
	s.mu.Lock()
	if err != nil {
		// Preserve existing working runtime/pool while surfacing the new ABI/load status.
		s.status = newStatus
		s.mu.Unlock()
		return newStatus
	}
	oldPool := s.pool
	oldRT := s.rt
	s.rt = newRT
	s.pool = newPool
	s.meta = newMeta
	s.status = newStatus
	s.lastStatAt = s.now()
	s.mu.Unlock()

	if oldPool != nil {
		_ = oldPool.Close(ctx)
	}
	if oldRT != nil {
		_ = oldRT.Close(ctx)
	}
	return newStatus
}

// Close deterministically closes the instance pool and compiled WASM runtime.
func (s *QwenWorkSigner) Close(ctx context.Context) error {
	s.mu.Lock()
	pool := s.pool
	rt := s.rt
	s.pool = nil
	s.rt = nil
	s.mu.Unlock()

	var err1, err2 error
	if pool != nil {
		err1 = pool.Close(ctx)
	}
	if rt != nil {
		err2 = rt.Close(ctx)
	}
	return errors.Join(err1, err2)
}

// DiscoverQwenWorkWasm locates and validates a QwenWork WASM file using explicit config,
// environment overrides (QWENWORK_WASM_PATH, QWENWORK_APP_PATH), or OS default app paths.
// It never reads user login/cookie directories such as ~/Library.
func DiscoverQwenWorkWasm(customPath, versionOverride, releaseOverride string) (*QwenWorkWasmMeta, error) {
	candidates := qwenWorkWasmCandidates(customPath)
	var chosen string
	var lastErr error
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if _, err := os.Stat(candidate); err == nil {
			chosen = candidate
			break
		} else {
			lastErr = err
		}
	}
	if chosen == "" {
		if lastErr != nil {
			return nil, fmt.Errorf("qwenwork wasm not found: %w", lastErr)
		}
		return nil, fmt.Errorf("qwenwork wasm not found: %w", os.ErrNotExist)
	}

	info, err := os.Stat(chosen)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("qwenwork wasm path %q is a directory", chosen)
	}
	if info.Size() < minQwenWorkWasmBytes || info.Size() > maxQwenWorkWasmBytes {
		return nil, fmt.Errorf("qwenwork wasm size %d bytes outside allowed [%d, %d]", info.Size(), minQwenWorkWasmBytes, maxQwenWorkWasmBytes)
	}

	raw, err := readBoundedWasmFile(chosen)
	if err != nil {
		return nil, err
	}
	if len(raw) < 4 || !bytes.Equal(raw[:4], []byte("\x00asm")) {
		return nil, fmt.Errorf("qwenwork wasm %q has invalid magic header", chosen)
	}

	sum := sha256.Sum256(raw)
	clientVer, releaseVer, verSource := resolveQwenWorkVersions(chosen, versionOverride, releaseOverride)
	return &QwenWorkWasmMeta{
		Path:           chosen,
		SHA256:         hex.EncodeToString(sum[:]),
		ByteSize:       info.Size(),
		ModTime:        info.ModTime(),
		ClientVersion:  clientVer,
		ReleaseVersion: releaseVer,
		VersionSource:  verSource,
	}, nil
}

func readBoundedWasmFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("qwenwork wasm path %q is a directory", path)
	}
	if info.Size() < minQwenWorkWasmBytes || info.Size() > maxQwenWorkWasmBytes {
		return nil, fmt.Errorf("qwenwork wasm size %d bytes outside allowed [%d, %d]", info.Size(), minQwenWorkWasmBytes, maxQwenWorkWasmBytes)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxQwenWorkWasmBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) < minQwenWorkWasmBytes || len(data) > maxQwenWorkWasmBytes {
		return nil, fmt.Errorf("qwenwork wasm size %d bytes outside allowed [%d, %d]", len(data), minQwenWorkWasmBytes, maxQwenWorkWasmBytes)
	}
	return data, nil
}

func qwenWorkWasmCandidates(customPath string) []string {
	if trimmed := strings.TrimSpace(customPath); trimmed != "" {
		return []string{trimmed}
	}
	if envWasm := strings.TrimSpace(os.Getenv("QWENWORK_WASM_PATH")); envWasm != "" {
		return []string{envWasm}
	}
	var candidates []string
	if envApp := strings.TrimSpace(os.Getenv("QWENWORK_APP_PATH")); envApp != "" {
		candidates = append(candidates,
			filepath.Join(envApp, "Contents", "Resources", "qoder-auth-wasm", "qoder_auth_wasm_bg.wasm"),
			filepath.Join(envApp, "resources", "qoder-auth-wasm", "qoder_auth_wasm_bg.wasm"),
			filepath.Join(envApp, "qoder_auth_wasm_bg.wasm"),
		)
	}
	switch runtime.GOOS {
	case "darwin":
		candidates = append(candidates,
			defaultQwenWorkWasmPathMac,
			"/Applications/QwenWork.app/Contents/Resources/qoder-auth-wasm/qoder_auth_wasm_bg.wasm",
		)
	case "windows":
		if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localAppData != "" {
			candidates = append(candidates,
				filepath.Join(localAppData, "Programs", "QwenWorkCN", "resources", "qoder-auth-wasm", "qoder_auth_wasm_bg.wasm"),
				filepath.Join(localAppData, "Programs", "QwenWork", "resources", "qoder-auth-wasm", "qoder_auth_wasm_bg.wasm"),
			)
		}
	default:
		candidates = append(candidates,
			"/opt/QwenWorkCN/resources/qoder-auth-wasm/qoder_auth_wasm_bg.wasm",
			"/opt/QwenWork/resources/qoder-auth-wasm/qoder_auth_wasm_bg.wasm",
			"/usr/lib/qwenwork/resources/qoder-auth-wasm/qoder_auth_wasm_bg.wasm",
		)
	}
	return candidates
}

func resolveQwenWorkVersions(wasmPath, versionOverride, releaseOverride string) (string, string, string) {
	clientVer := strings.TrimSpace(versionOverride)
	releaseVer := strings.TrimSpace(releaseOverride)
	if clientVer != "" && releaseVer != "" {
		return clientVer, releaseVer, "config"
	}

	asarClient, asarRelease := readQwenWorkVersionsFromASAR(filepath.Join(filepath.Dir(wasmPath), "..", "app.asar"))
	fromASAR := false
	if clientVer == "" && asarClient != "" {
		clientVer = asarClient
		fromASAR = true
	}
	if releaseVer == "" && asarRelease != "" {
		releaseVer = asarRelease
		fromASAR = true
	}
	usedFallback := false
	if clientVer == "" {
		clientVer = defaultQwenWorkClientVersion
		usedFallback = true
	}
	if releaseVer == "" {
		releaseVer = defaultQwenWorkReleaseVersion
		usedFallback = true
	}
	if usedFallback {
		return clientVer, releaseVer, "fallback"
	}
	if fromASAR {
		return clientVer, releaseVer, "asar"
	}
	return clientVer, releaseVer, "config"
}

func readQwenWorkVersionsFromASAR(asarPath string) (string, string) {
	f, err := os.Open(asarPath)
	if err != nil {
		return "", ""
	}
	defer f.Close()

	// Electron ASAR header: [4B magic/pickle][4B headerPickleSize][4B payloadLen][4B jsonLen][json...]
	var hdr [16]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return "", ""
	}
	jsonLen := binary.LittleEndian.Uint32(hdr[12:16])
	if jsonLen == 0 || jsonLen > maxASARHeaderBytes {
		return "", ""
	}
	headerJSON := make([]byte, jsonLen)
	if _, err := io.ReadFull(f, headerJSON); err != nil {
		return "", ""
	}
	// ASAR file payload starts immediately after the 8-byte header size + aligned header pickle.
	headerPickleSize := binary.LittleEndian.Uint32(hdr[4:8])
	dataOffset := int64(8) + int64(headerPickleSize)

	var root struct {
		Files map[string]struct {
			Offset string `json:"offset"`
			Size   int64  `json:"size"`
		} `json:"files"`
	}
	if err := json.Unmarshal(headerJSON, &root); err != nil {
		return "", ""
	}
	pkgEntry, ok := root.Files["package.json"]
	if !ok || pkgEntry.Size <= 0 || pkgEntry.Size > 64*1024 {
		return "", ""
	}
	var relOffset int64
	if _, err := fmt.Sscan(pkgEntry.Offset, &relOffset); err != nil {
		return "", ""
	}
	pkgBytes := make([]byte, pkgEntry.Size)
	if _, err := f.ReadAt(pkgBytes, dataOffset+relOffset); err != nil {
		return "", ""
	}
	var pkg struct {
		Version            string `json:"version"`
		QwenWorkUpgradeVer string `json:"qoderworkUpgradeVersion"`
	}
	if err := json.Unmarshal(pkgBytes, &pkg); err != nil {
		return "", ""
	}
	return strings.TrimSpace(pkg.Version), strings.TrimSpace(pkg.QwenWorkUpgradeVer)
}

func qwenWorkBaseURL(gatewayHost string) string {
	host := strings.TrimSpace(gatewayHost)
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimRight(host, "/")
	if host == "" {
		return defaultQwenWorkBaseURL
	}
	return "https://" + host
}

func validateQwenWorkSignedURL(rawURL, expectedHost string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid qwenwork signed URL: %w", err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("qwenwork signed URL scheme %q must be https", u.Scheme)
	}
	if expectedHost != "" && !strings.EqualFold(u.Host, expectedHost) {
		return fmt.Errorf("qwenwork signed URL host %q does not match expected %q", u.Host, expectedHost)
	}
	if u.Path != qwenWorkExpectedInferPath {
		return fmt.Errorf("qwenwork signed URL path %q does not match expected %q", u.Path, qwenWorkExpectedInferPath)
	}
	return nil
}
