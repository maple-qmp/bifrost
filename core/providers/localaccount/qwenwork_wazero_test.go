package localaccount

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type syntheticWasmOpts struct {
	omitImport         string
	renameImport       map[string]string
	wrongImportModule  string
	wrongImportSig     string
	omitExport         string
	omitMemory         bool
	wrongExportSig     string
	corruptHeaderBytes bool
}

// buildSyntheticQwenWorkWasm constructs a self-contained WebAssembly binary matching
// the QwenWork 2.5.2 wasm-bindgen ABI (with optional mutations for negative ABI tests).
func buildSyntheticQwenWorkWasm(opts syntheticWasmOpts) []byte {
	if opts.corruptHeaderBytes {
		return []byte("not-a-wasm-binary")
	}

	type funcSig struct {
		params  []byte
		results []byte
	}
	const (
		vtI32 byte = 0x7f
		vtF64 byte = 0x7c
	)

	importSpecs := []struct {
		name string
		sig  funcSig
	}{
		{"__wbindgen_object_drop_ref", funcSig{[]byte{vtI32}, nil}},
		{"__wbg_set_08463b1df38a7e29", funcSig{[]byte{vtI32, vtI32, vtI32}, []byte{vtI32}}},
		{"__wbg_getRandomValues_d49329ff89a07af1", funcSig{[]byte{vtI32, vtI32}, nil}},
		{"__wbg_crypto_38df2bab126b63dc", funcSig{[]byte{vtI32}, []byte{vtI32}}},
		{"__wbg_process_44c7a14e11e9f69e", funcSig{[]byte{vtI32}, []byte{vtI32}}},
		{"__wbg_versions_276b2795b1c6a219", funcSig{[]byte{vtI32}, []byte{vtI32}}},
		{"__wbg_node_84ea875411254db1", funcSig{[]byte{vtI32}, []byte{vtI32}}},
		{"__wbg_require_b4edbdcf3e2a1ef0", funcSig{nil, []byte{vtI32}}},
		{"__wbg_msCrypto_bd5a034af96bcba6", funcSig{[]byte{vtI32}, []byte{vtI32}}},
		{"__wbg_getRandomValues_c44a50d8cfdaebeb", funcSig{[]byte{vtI32, vtI32}, nil}},
		{"__wbg_randomFillSync_6c25eac9869eb53c", funcSig{[]byte{vtI32, vtI32}, nil}},
		{"__wbg_call_d578befcc3145dee", funcSig{[]byte{vtI32, vtI32, vtI32}, []byte{vtI32}}},
		{"__wbindgen_object_clone_ref", funcSig{[]byte{vtI32}, []byte{vtI32}}},
		{"__wbg_new_with_length_9cedd08484b73942", funcSig{[]byte{vtI32}, []byte{vtI32}}},
		{"__wbg_length_0c32cb8543c8e4c8", funcSig{[]byte{vtI32}, []byte{vtI32}}},
		{"__wbg_prototypesetcall_3e05eb9545565046", funcSig{[]byte{vtI32, vtI32, vtI32}, nil}},
		{"__wbg_subarray_0f98d3fb634508ad", funcSig{[]byte{vtI32, vtI32, vtI32}, []byte{vtI32}}},
		{"__wbg_new_99cabae501c0a8a0", funcSig{nil, []byte{vtI32}}},
		{"__wbg_now_88621c9c9a4f3ffc", funcSig{nil, []byte{vtF64}}},
		{"__wbg_static_accessor_GLOBAL_THIS_a1248013d790bf5f", funcSig{nil, []byte{vtI32}}},
		{"__wbg_static_accessor_SELF_24f78b6d23f286ea", funcSig{nil, []byte{vtI32}}},
		{"__wbg_static_accessor_GLOBAL_f2e0f995a21329ff", funcSig{nil, []byte{vtI32}}},
		{"__wbg_static_accessor_WINDOW_59fd959c540fe405", funcSig{nil, []byte{vtI32}}},
		{"__wbg___wbindgen_throw_81fc77679af83bc6", funcSig{[]byte{vtI32, vtI32}, nil}},
		{"__wbg_Error_2e59b1b37a9a34c3", funcSig{[]byte{vtI32, vtI32}, []byte{vtI32}}},
		{"__wbg___wbindgen_is_object_40c5a80572e8f9d3", funcSig{[]byte{vtI32}, []byte{vtI32}}},
		{"__wbg___wbindgen_is_string_b29b5c5a8065ba1a", funcSig{[]byte{vtI32}, []byte{vtI32}}},
		{"__wbg___wbindgen_is_function_49868bde5eb1e745", funcSig{[]byte{vtI32}, []byte{vtI32}}},
		{"__wbg___wbindgen_is_undefined_c0cca72b82b86f4d", funcSig{[]byte{vtI32}, []byte{vtI32}}},
		{"__wbindgen_cast_0000000000000001", funcSig{[]byte{vtI32, vtI32}, []byte{vtI32}}},
		{"__wbindgen_cast_0000000000000002", funcSig{[]byte{vtI32, vtI32}, []byte{vtI32}}},
	}

	var types []funcSig
	internSig := func(sig funcSig) uint32 {
		for idx, existing := range types {
			if bytes.Equal(existing.params, sig.params) && bytes.Equal(existing.results, sig.results) {
				return uint32(idx)
			}
		}
		types = append(types, sig)
		return uint32(len(types) - 1)
	}

	type impEntry struct {
		mod     string
		name    string
		typeIdx uint32
	}
	var imports []impEntry
	impIdxByName := make(map[string]uint32, len(importSpecs))
	for _, sp := range importSpecs {
		if sp.name == opts.omitImport {
			continue
		}
		mod := qwenWorkWasmImportMod
		if opts.wrongImportModule != "" && sp.name == "__wbg_now_88621c9c9a4f3ffc" {
			mod = opts.wrongImportModule
		}
		name := sp.name
		if renamed, ok := opts.renameImport[sp.name]; ok {
			name = renamed
		}
		sig := sp.sig
		if sp.name == opts.wrongImportSig {
			sig = funcSig{[]byte{vtI32}, []byte{vtI32}}
			if len(sp.sig.params) == 1 && len(sp.sig.results) == 1 {
				sig = funcSig{[]byte{vtI32, vtI32}, []byte{vtI32}}
			}
		}
		impIdxByName[sp.name] = uint32(len(imports))
		imports = append(imports, impEntry{mod: mod, name: name, typeIdx: internSig(sig)})
	}

	// Static data placed at offset 0x1000.
	type staticSlice struct {
		ptr uint32
		len uint32
	}
	var dataBuf bytes.Buffer
	const dataBase = 0x1000
	addStr := func(s string) staticSlice {
		ptr := uint32(dataBase + dataBuf.Len())
		dataBuf.WriteString(s)
		return staticSlice{ptr: ptr, len: uint32(len(s))}
	}
	authJSON := addStr(`{"encrypt_user_info":"enc-u","key":"k-1"}`)
	signedURL := addStr(`https://gateway.qwenwork.cn/algo/api/v2/service/pro/sse/agent_chat_generation?FetchKeys=llm_model_result&AgentId=agent_common&Encode=1`)
	signedBody := addStr(`SYNTHETIC_ENCODED_BODY`)
	hdrKey1 := addStr(`Authorization`)
	hdrVal1 := addStr(`Bearer synthetic-token`)
	hdrKey2 := addStr(`Cosy-Key`)
	hdrVal2 := addStr(`synthetic-cosy-key`)
	errMsg := addStr(`synthetic wasm error`)
	throwMsg := addStr(`synthetic wasm throw panic`)

	type definedFunc struct {
		exportName string
		typeIdx    uint32
		locals     []byte
		body       []byte
	}
	var funcs []definedFunc
	numImports := uint32(len(imports))
	addFunc := func(name string, sig funcSig, locals []byte, body []byte) uint32 {
		if opts.wrongExportSig == name {
			sig = funcSig{[]byte{vtI32, vtI32, vtI32}, []byte{vtI32}}
		}
		idx := numImports + uint32(len(funcs))
		funcs = append(funcs, definedFunc{
			exportName: name,
			typeIdx:    internSig(sig),
			locals:     locals,
			body:       body,
		})
		return idx
	}

	var uleb func(buf *bytes.Buffer, v uint32)
	uleb = func(buf *bytes.Buffer, v uint32) {
		for {
			b := byte(v & 0x7f)
			v >>= 7
			if v != 0 {
				b |= 0x80
			}
			buf.WriteByte(b)
			if v == 0 {
				break
			}
		}
	}
	var sleb func(buf *bytes.Buffer, v int32)
	sleb = func(buf *bytes.Buffer, v int32) {
		more := true
		for more {
			b := byte(v & 0x7f)
			v >>= 7
			if (v == 0 && (b&0x40) == 0) || (v == -1 && (b&0x40) != 0) {
				more = false
			} else {
				b |= 0x80
			}
			buf.WriteByte(b)
		}
	}
	i32Const := func(buf *bytes.Buffer, v int32) {
		buf.WriteByte(0x41) // i32.const
		sleb(buf, v)
	}
	localGet := func(buf *bytes.Buffer, idx uint32) {
		buf.WriteByte(0x20)
		uleb(buf, idx)
	}
	localSet := func(buf *bytes.Buffer, idx uint32) {
		buf.WriteByte(0x21)
		uleb(buf, idx)
	}
	localTee := func(buf *bytes.Buffer, idx uint32) {
		buf.WriteByte(0x22)
		uleb(buf, idx)
	}
	globalGet := func(buf *bytes.Buffer, idx uint32) {
		buf.WriteByte(0x23)
		uleb(buf, idx)
	}
	globalSet := func(buf *bytes.Buffer, idx uint32) {
		buf.WriteByte(0x24)
		uleb(buf, idx)
	}
	call := func(buf *bytes.Buffer, idx uint32) {
		buf.WriteByte(0x10)
		uleb(buf, idx)
	}
	i32Store := func(buf *bytes.Buffer, offset uint32) {
		buf.Write([]byte{0x36, 0x02}) // align=2
		uleb(buf, offset)
	}

	// Helpers to emit a byte copy loop from static srcPtr to alloc'd dstPtr,
	// then write (dstPtr, len) to retPtr+0 and retPtr+4.
	var allocFnIdx uint32
	emitAllocCopyReturn := func(retPtrLocal, iterLocal, dstLocal uint32, sl staticSlice) []byte {
		var b bytes.Buffer
		i32Const(&b, int32(sl.len))
		i32Const(&b, 1)
		call(&b, allocFnIdx)
		localSet(&b, dstLocal)

		i32Const(&b, 0)
		localSet(&b, iterLocal)

		// block { loop { br_if 1 (i >= len); mem[dst+i] = mem[src+i]; i++; br 0 } }
		b.Write([]byte{0x02, 0x40, 0x03, 0x40})
		localGet(&b, iterLocal)
		i32Const(&b, int32(sl.len))
		b.WriteByte(0x4f) // i32.ge_u
		b.Write([]byte{0x0d, 0x01})

		localGet(&b, dstLocal)
		localGet(&b, iterLocal)
		b.WriteByte(0x6a) // i32.add
		i32Const(&b, int32(sl.ptr))
		localGet(&b, iterLocal)
		b.WriteByte(0x6a)                 // i32.add
		b.Write([]byte{0x2d, 0x00, 0x00}) // i32.load8_u
		b.Write([]byte{0x3a, 0x00, 0x00}) // i32.store8

		localGet(&b, iterLocal)
		i32Const(&b, 1)
		b.WriteByte(0x6a)
		localSet(&b, iterLocal)
		b.Write([]byte{0x0c, 0x00}) // br 0
		b.Write([]byte{0x0b, 0x0b}) // end loop, end block

		localGet(&b, retPtrLocal)
		localGet(&b, dstLocal)
		i32Store(&b, 0)
		localGet(&b, retPtrLocal)
		i32Const(&b, int32(sl.len))
		i32Store(&b, 4)
		b.WriteByte(0x0b)
		return b.Bytes()
	}

	// 1. __wbindgen_add_to_stack_pointer(delta i32) -> i32
	{
		var b bytes.Buffer
		globalGet(&b, 0)
		localGet(&b, 0)
		b.WriteByte(0x6a) // i32.add
		globalSet(&b, 0)
		globalGet(&b, 0)
		b.WriteByte(0x0b)
		addFunc("__wbindgen_add_to_stack_pointer", funcSig{[]byte{vtI32}, []byte{vtI32}}, nil, b.Bytes())
	}

	// 2. __wbindgen_export(idx i32) -> ()
	{
		var b bytes.Buffer
		if dropIdx, ok := impIdxByName["__wbindgen_object_drop_ref"]; ok {
			localGet(&b, 0)
			call(&b, dropIdx)
		}
		b.WriteByte(0x0b)
		addFunc("__wbindgen_export", funcSig{[]byte{vtI32}, nil}, nil, b.Bytes())
	}

	// 3. __wbindgen_export2(size, align i32) -> i32
	{
		var b bytes.Buffer
		globalGet(&b, 1)
		localSet(&b, 2) // old = heapNext
		globalGet(&b, 1)
		localGet(&b, 0)
		b.WriteByte(0x6a)
		globalSet(&b, 1)
		localGet(&b, 2)
		b.WriteByte(0x0b)
		allocFnIdx = addFunc("__wbindgen_export2", funcSig{[]byte{vtI32, vtI32}, []byte{vtI32}}, []byte{vtI32}, b.Bytes())
	}

	// 4. __wbindgen_export3(oldPtr, oldSize, newSize, align) -> i32
	{
		var b bytes.Buffer
		localGet(&b, 2)
		localGet(&b, 3)
		call(&b, allocFnIdx)
		b.WriteByte(0x0b)
		addFunc("__wbindgen_export3", funcSig{[]byte{vtI32, vtI32, vtI32, vtI32}, []byte{vtI32}}, nil, b.Bytes())
	}

	// 5. __wbindgen_export4(ptr, size, align) -> ()
	addFunc("__wbindgen_export4", funcSig{[]byte{vtI32, vtI32, vtI32}, nil}, nil, []byte{0x0b})

	// 6. generate_runtime_auth_fields(retPtr, argPtr, argLen) -> ()
	{
		var b bytes.Buffer
		// Exercise host clock + RNG imports when present and not deliberately signature-mutated.
		if nowIdx, ok := impIdxByName["__wbg_now_88621c9c9a4f3ffc"]; ok && opts.wrongImportSig != "__wbg_now_88621c9c9a4f3ffc" {
			call(&b, nowIdx)
			b.WriteByte(0x1a) // drop
		}
		if rngIdx, ok := impIdxByName["__wbg_getRandomValues_d49329ff89a07af1"]; ok && opts.wrongImportSig != "__wbg_getRandomValues_d49329ff89a07af1" {
			i32Const(&b, 0x5000)
			i32Const(&b, 8)
			call(&b, rngIdx)
		}
		// Copy authJSON to newly allocated memory and set retPtr+0/4/8/12.
		copyBody := emitAllocCopyReturn(0, 3, 4, authJSON)
		b.Write(copyBody[:len(copyBody)-1]) // omit trailing 0x0b
		localGet(&b, 0)
		i32Const(&b, 0)
		i32Store(&b, 8)
		localGet(&b, 0)
		i32Const(&b, 0)
		i32Store(&b, 12)
		b.WriteByte(0x0b)
		addFunc("generate_runtime_auth_fields", funcSig{[]byte{vtI32, vtI32, vtI32}, nil}, []byte{vtI32, vtI32}, b.Bytes())
	}

	// 7. qodercontext_new(retPtr, p1, l1, p2, l2, p3, l3, p4, l4) -> ()
	// Note: if userInfo (p3, l3) starts with '{' and second byte is 'b' (i.e. "{bad..."), return Result::Err.
	{
		var b bytes.Buffer
		if errFnIdx, ok := impIdxByName["__wbg_Error_2e59b1b37a9a34c3"]; ok {
			// Check l3 >= 2 && mem[p3+1] == 'b'
			localGet(&b, 6) // l3
			i32Const(&b, 2)
			b.WriteByte(0x4f)           // i32.ge_u
			b.Write([]byte{0x04, 0x40}) // if
			localGet(&b, 5)             // p3
			i32Const(&b, 1)
			b.WriteByte(0x6a)
			b.Write([]byte{0x2d, 0x00, 0x00}) // i32.load8_u
			i32Const(&b, 'b')
			b.WriteByte(0x46)           // i32.eq
			b.Write([]byte{0x04, 0x40}) // if
			localGet(&b, 0)
			i32Const(&b, 0)
			i32Store(&b, 0)
			localGet(&b, 0)
			i32Const(&b, int32(errMsg.ptr))
			i32Const(&b, int32(errMsg.len))
			call(&b, errFnIdx)
			i32Store(&b, 4)
			localGet(&b, 0)
			i32Const(&b, 1)
			i32Store(&b, 8)
			b.WriteByte(0x0f) // return
			b.WriteByte(0x0b) // end inner if
			b.WriteByte(0x0b) // end outer if
		}
		localGet(&b, 0)
		i32Const(&b, 0x3000)
		i32Store(&b, 0)
		localGet(&b, 0)
		i32Const(&b, 0)
		i32Store(&b, 4)
		localGet(&b, 0)
		i32Const(&b, 0)
		i32Store(&b, 8)
		b.WriteByte(0x0b)
		addFunc("qodercontext_new", funcSig{[]byte{vtI32, vtI32, vtI32, vtI32, vtI32, vtI32, vtI32, vtI32, vtI32}, nil}, nil, b.Bytes())
	}

	// 8. __wbg_qodercontext_free(ptr, flags) -> ()
	addFunc("__wbg_qodercontext_free", funcSig{[]byte{vtI32, vtI32}, nil}, nil, []byte{0x0b})

	// 9. qodercontext_prepareInferRequest(retPtr, ctxPtr, epPtr, epLen, bodyPtr, bodyLen, modelPtr, modelLen, srcPtr, srcLen) -> ()
	// Fault injection via first byte of body:
	//   '!' -> calls __wbg___wbindgen_throw (triggers Go panic inside host function)
	//   '#' -> executes wasm unreachable (triggers wazero trap)
	//   '?' -> returns Result::Err using __wbg_Error
	{
		var b bytes.Buffer
		// Enforce real 2.5.2 endpoint semantics: endpoint must be a base URL ("https://..."),
		// otherwise requestresult_url returns an empty string.
		i32Const(&b, 0)
		globalSet(&b, 2)
		localGet(&b, 3) // epLen
		i32Const(&b, 8)
		b.WriteByte(0x4f)           // i32.ge_u
		b.Write([]byte{0x04, 0x40}) // if epLen >= 8
		localGet(&b, 2)             // epPtr
		b.Write([]byte{0x28, 0x00, 0x00})
		i32Const(&b, 0x70747468) // "http" (little-endian)
		b.WriteByte(0x46)        // i32.eq
		b.Write([]byte{0x04, 0x40})
		localGet(&b, 2)
		b.Write([]byte{0x28, 0x00, 0x04})
		i32Const(&b, 0x2f2f3a73) // "s://" (little-endian)
		b.WriteByte(0x46)        // i32.eq
		b.Write([]byte{0x04, 0x40})
		i32Const(&b, 1)
		globalSet(&b, 2)
		b.WriteByte(0x0b)
		b.WriteByte(0x0b)
		b.WriteByte(0x0b)

		localGet(&b, 5) // bodyLen
		i32Const(&b, 1)
		b.WriteByte(0x4f)           // i32.ge_u
		b.Write([]byte{0x04, 0x40}) // if bodyLen >= 1
		localGet(&b, 4)             // bodyPtr
		b.Write([]byte{0x2d, 0x00, 0x00})
		localTee(&b, 10) // local 10 = first byte

		if throwIdx, ok := impIdxByName["__wbg___wbindgen_throw_81fc77679af83bc6"]; ok {
			i32Const(&b, '!')
			b.WriteByte(0x46)
			b.Write([]byte{0x04, 0x40})
			i32Const(&b, int32(throwMsg.ptr))
			i32Const(&b, int32(throwMsg.len))
			call(&b, throwIdx)
			b.WriteByte(0x0b)
		} else {
			b.WriteByte(0x1a)
		}

		localGet(&b, 10)
		i32Const(&b, '#')
		b.WriteByte(0x46)
		b.Write([]byte{0x04, 0x40})
		b.WriteByte(0x00) // unreachable
		b.WriteByte(0x0b)

		if errFnIdx, ok := impIdxByName["__wbg_Error_2e59b1b37a9a34c3"]; ok {
			localGet(&b, 10)
			i32Const(&b, '?')
			b.WriteByte(0x46)
			b.Write([]byte{0x04, 0x40})
			localGet(&b, 0)
			i32Const(&b, 0)
			i32Store(&b, 0)
			localGet(&b, 0)
			i32Const(&b, int32(errMsg.ptr))
			i32Const(&b, int32(errMsg.len))
			call(&b, errFnIdx)
			i32Store(&b, 4)
			localGet(&b, 0)
			i32Const(&b, 1)
			i32Store(&b, 8)
			b.WriteByte(0x0f) // return
			b.WriteByte(0x0b)
		}
		b.WriteByte(0x0b) // end outer if

		localGet(&b, 0)
		i32Const(&b, 0x4000)
		i32Store(&b, 0)
		localGet(&b, 0)
		i32Const(&b, 0)
		i32Store(&b, 4)
		localGet(&b, 0)
		i32Const(&b, 0)
		i32Store(&b, 8)
		b.WriteByte(0x0b)
		addFunc("qodercontext_prepareInferRequest", funcSig{[]byte{vtI32, vtI32, vtI32, vtI32, vtI32, vtI32, vtI32, vtI32, vtI32, vtI32}, nil}, []byte{vtI32}, b.Bytes())
	}

	// 10. __wbg_requestresult_free(ptr, flags) -> ()
	addFunc("__wbg_requestresult_free", funcSig{[]byte{vtI32, vtI32}, nil}, nil, []byte{0x0b})

	// 11. requestresult_headers(resPtr) -> i32 (externref map)
	{
		var b bytes.Buffer
		newMapIdx := impIdxByName["__wbg_new_99cabae501c0a8a0"]
		castStrIdx := impIdxByName["__wbindgen_cast_0000000000000002"]
		setMapIdx := impIdxByName["__wbg_set_08463b1df38a7e29"]
		dropIdx := impIdxByName["__wbindgen_object_drop_ref"]
		if newMapIdx != 0 || opts.omitImport != "__wbg_new_99cabae501c0a8a0" {
			call(&b, newMapIdx)
			localSet(&b, 1) // mapRef
			for _, pair := range [][2]staticSlice{{hdrKey1, hdrVal1}, {hdrKey2, hdrVal2}} {
				i32Const(&b, int32(pair[0].ptr))
				i32Const(&b, int32(pair[0].len))
				call(&b, castStrIdx)
				localSet(&b, 2) // keyRef
				i32Const(&b, int32(pair[1].ptr))
				i32Const(&b, int32(pair[1].len))
				call(&b, castStrIdx)
				localSet(&b, 3) // valRef
				localGet(&b, 1)
				localGet(&b, 2)
				localGet(&b, 3)
				call(&b, setMapIdx)
				call(&b, dropIdx) // drop returned map ref
				localGet(&b, 2)
				call(&b, dropIdx) // drop keyRef
				localGet(&b, 3)
				call(&b, dropIdx) // drop valRef
			}
			localGet(&b, 1)
		} else {
			i32Const(&b, 0)
		}
		b.WriteByte(0x0b)
		addFunc("requestresult_headers", funcSig{[]byte{vtI32}, []byte{vtI32}}, []byte{vtI32, vtI32, vtI32}, b.Bytes())
	}

	// 12. requestresult_headerCount(resPtr) -> i32
	{
		var b bytes.Buffer
		i32Const(&b, 2)
		b.WriteByte(0x0b)
		addFunc("requestresult_headerCount", funcSig{[]byte{vtI32}, []byte{vtI32}}, nil, b.Bytes())
	}

	// 13. requestresult_url(retPtr, resPtr) -> ()
	{
		var b bytes.Buffer
		globalGet(&b, 2)
		b.WriteByte(0x45)           // i32.eqz
		b.Write([]byte{0x04, 0x40}) // if !endpointValid
		localGet(&b, 0)
		i32Const(&b, 0)
		i32Store(&b, 0)
		localGet(&b, 0)
		i32Const(&b, 0)
		i32Store(&b, 4)
		b.WriteByte(0x0f) // return empty URL
		b.WriteByte(0x0b)
		b.Write(emitAllocCopyReturn(0, 2, 3, signedURL))
		addFunc("requestresult_url", funcSig{[]byte{vtI32, vtI32}, nil}, []byte{vtI32, vtI32}, b.Bytes())
	}

	// 14. requestresult_body(retPtr, resPtr) -> ()
	addFunc("requestresult_body", funcSig{[]byte{vtI32, vtI32}, nil}, []byte{vtI32, vtI32}, emitAllocCopyReturn(0, 2, 3, signedBody))

	// Encode WASM sections.
	var mod bytes.Buffer
	mod.Write([]byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00})
	writeSection := func(id byte, payload []byte) {
		mod.WriteByte(id)
		uleb(&mod, uint32(len(payload)))
		mod.Write(payload)
	}
	writeStr := func(buf *bytes.Buffer, s string) {
		uleb(buf, uint32(len(s)))
		buf.WriteString(s)
	}

	// Section 1: Type
	{
		var s bytes.Buffer
		uleb(&s, uint32(len(types)))
		for _, sig := range types {
			s.WriteByte(0x60)
			uleb(&s, uint32(len(sig.params)))
			s.Write(sig.params)
			uleb(&s, uint32(len(sig.results)))
			s.Write(sig.results)
		}
		writeSection(1, s.Bytes())
	}
	// Section 2: Import
	{
		var s bytes.Buffer
		uleb(&s, uint32(len(imports)))
		for _, imp := range imports {
			writeStr(&s, imp.mod)
			writeStr(&s, imp.name)
			s.WriteByte(0x00) // func import
			uleb(&s, imp.typeIdx)
		}
		writeSection(2, s.Bytes())
	}
	// Section 3: Function
	{
		var s bytes.Buffer
		uleb(&s, uint32(len(funcs)))
		for _, f := range funcs {
			uleb(&s, f.typeIdx)
		}
		writeSection(3, s.Bytes())
	}
	// Section 5: Memory (64 pages = 4 MiB)
	{
		var s bytes.Buffer
		uleb(&s, 1)
		s.WriteByte(0x00) // min only
		uleb(&s, 64)
		writeSection(5, s.Bytes())
	}
	// Section 6: Global
	{
		var s bytes.Buffer
		uleb(&s, 3)
		// global 0: stackPtr = 65536 (grows down toward 0x8000)
		s.Write([]byte{vtI32, 0x01, 0x41})
		sleb(&s, 65536)
		s.WriteByte(0x0b)
		// global 1: heapNext = 131072 (grows up from 0x20000, isolated from stack)
		s.Write([]byte{vtI32, 0x01, 0x41})
		sleb(&s, 131072)
		s.WriteByte(0x0b)
		// global 2: endpointValid = 1
		s.Write([]byte{vtI32, 0x01, 0x41})
		sleb(&s, 1)
		s.WriteByte(0x0b)
		writeSection(6, s.Bytes())
	}
	// Section 7: Export
	{
		var s bytes.Buffer
		var exportFuncs []definedFunc
		for _, f := range funcs {
			if f.exportName != opts.omitExport {
				exportFuncs = append(exportFuncs, f)
			}
		}
		exportCount := len(exportFuncs)
		if !opts.omitMemory {
			exportCount++
		}
		uleb(&s, uint32(exportCount))
		if !opts.omitMemory {
			writeStr(&s, "memory")
			s.Write([]byte{0x02, 0x00})
		}
		for i, f := range funcs {
			if f.exportName == opts.omitExport {
				continue
			}
			writeStr(&s, f.exportName)
			s.WriteByte(0x00)
			uleb(&s, numImports+uint32(i))
		}
		writeSection(7, s.Bytes())
	}
	// Section 10: Code
	{
		var s bytes.Buffer
		uleb(&s, uint32(len(funcs)))
		for _, f := range funcs {
			var fb bytes.Buffer
			if len(f.locals) == 0 {
				uleb(&fb, 0)
			} else {
				uleb(&fb, 1)
				uleb(&fb, uint32(len(f.locals)))
				fb.WriteByte(f.locals[0])
			}
			fb.Write(f.body)
			uleb(&s, uint32(fb.Len()))
			s.Write(fb.Bytes())
		}
		writeSection(10, s.Bytes())
	}
	// Section 11: Data
	{
		var s bytes.Buffer
		uleb(&s, 1)
		s.WriteByte(0x00) // active memory 0
		i32Const(&s, dataBase)
		s.WriteByte(0x0b)
		uleb(&s, uint32(dataBuf.Len()))
		s.Write(dataBuf.Bytes())
		writeSection(11, s.Bytes())
	}
	// Verify minimal binary magic + version bytes (sanity check).
	out := mod.Bytes()
	if binary.LittleEndian.Uint32(out[:4]) != 0x6d736100 {
		panic("invalid synthetic wasm magic")
	}
	return out
}

func syntheticQwenSignInput(seq int) QwenWorkSignInput {
	return QwenWorkSignInput{
		UID:         "fake-uid-0001",
		Name:        "Fake User",
		Email:       "fake@example.invalid",
		AccessToken: "fake-access-token",
		MachineID:   "00000000-0000-4000-8000-000000000001",
		CosyVersion: "2.5.2",
		Endpoint:    "https://gateway.qwenwork.cn",
		ModelKey:    "qwork-auto",
		Source:      "system",
		Body:        `{"seq":` + string(rune('0'+(seq%10))) + `}`,
	}
}

func TestQwenWorkWasmABIPreflight(t *testing.T) {
	ctx := context.Background()

	t.Run("happy_path", func(t *testing.T) {
		rt, err := newQwenWorkWasmRuntimeFromBytes(ctx, buildSyntheticQwenWorkWasm(syntheticWasmOpts{}))
		require.NoError(t, err)
		defer func() { require.NoError(t, rt.Close(ctx)) }()

		require.Len(t, rt.sha256Hex, 64)
		require.NotZero(t, rt.byteSize)
	})

	t.Run("missing_import", func(t *testing.T) {
		_, err := newQwenWorkWasmRuntimeFromBytes(ctx, buildSyntheticQwenWorkWasm(syntheticWasmOpts{
			omitImport: "__wbg_now_88621c9c9a4f3ffc",
		}))
		var abiErr *QwenWorkABIError
		require.ErrorAs(t, err, &abiErr)
		require.Contains(t, abiErr.MissingImports, "./qoder_auth_wasm_bg.js::__wbg_now_88621c9c9a4f3ffc")
	})

	t.Run("hash_drifted_import_no_prefix_guess", func(t *testing.T) {
		_, err := newQwenWorkWasmRuntimeFromBytes(ctx, buildSyntheticQwenWorkWasm(syntheticWasmOpts{
			renameImport: map[string]string{
				"__wbg_set_08463b1df38a7e29": "__wbg_set_deadbeefcafebabe",
			},
		}))
		var abiErr *QwenWorkABIError
		require.ErrorAs(t, err, &abiErr)
		require.Contains(t, abiErr.UnexpectedImports, "./qoder_auth_wasm_bg.js::__wbg_set_deadbeefcafebabe")
		require.Contains(t, abiErr.MissingImports, "./qoder_auth_wasm_bg.js::__wbg_set_08463b1df38a7e29")
	})

	t.Run("unexpected_import_module", func(t *testing.T) {
		_, err := newQwenWorkWasmRuntimeFromBytes(ctx, buildSyntheticQwenWorkWasm(syntheticWasmOpts{
			wrongImportModule: "./other_module.js",
		}))
		var abiErr *QwenWorkABIError
		require.ErrorAs(t, err, &abiErr)
		require.Contains(t, abiErr.UnexpectedImports, "./other_module.js::__wbg_now_88621c9c9a4f3ffc")
	})

	t.Run("import_signature_mismatch", func(t *testing.T) {
		_, err := newQwenWorkWasmRuntimeFromBytes(ctx, buildSyntheticQwenWorkWasm(syntheticWasmOpts{
			wrongImportSig: "__wbg_now_88621c9c9a4f3ffc",
		}))
		var abiErr *QwenWorkABIError
		require.ErrorAs(t, err, &abiErr)
		require.NotEmpty(t, abiErr.SignatureMismatches)
		require.Contains(t, abiErr.Error(), "__wbg_now_88621c9c9a4f3ffc")
	})

	t.Run("export_signature_mismatch", func(t *testing.T) {
		_, err := newQwenWorkWasmRuntimeFromBytes(ctx, buildSyntheticQwenWorkWasm(syntheticWasmOpts{
			wrongExportSig: "requestresult_headerCount",
		}))
		var abiErr *QwenWorkABIError
		require.ErrorAs(t, err, &abiErr)
		require.NotEmpty(t, abiErr.SignatureMismatches)
		require.Contains(t, abiErr.Error(), "requestresult_headerCount")
	})

	t.Run("missing_function_export", func(t *testing.T) {
		_, err := newQwenWorkWasmRuntimeFromBytes(ctx, buildSyntheticQwenWorkWasm(syntheticWasmOpts{
			omitExport: "qodercontext_prepareInferRequest",
		}))
		var abiErr *QwenWorkABIError
		require.ErrorAs(t, err, &abiErr)
		require.Contains(t, abiErr.MissingExports, "qodercontext_prepareInferRequest")
	})

	t.Run("missing_memory_export", func(t *testing.T) {
		_, err := newQwenWorkWasmRuntimeFromBytes(ctx, buildSyntheticQwenWorkWasm(syntheticWasmOpts{
			omitMemory: true,
		}))
		var abiErr *QwenWorkABIError
		require.ErrorAs(t, err, &abiErr)
		require.Contains(t, abiErr.MissingExports, "memory")
	})
}

func TestQwenWorkWasmSignAndZeroHeapLeak(t *testing.T) {
	ctx := context.Background()
	rt, err := newQwenWorkWasmRuntimeFromBytes(ctx, buildSyntheticQwenWorkWasm(syntheticWasmOpts{}))
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close(ctx)) }()

	inst, err := rt.newInstance(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, inst.Close(ctx)) }()

	for i := 0; i < 100; i++ {
		res, err := inst.PrepareInfer(ctx, syntheticQwenSignInput(i))
		require.NoError(t, err)
		u, err := url.Parse(res.URL)
		require.NoError(t, err)
		require.Equal(t, "https", u.Scheme)
		require.Equal(t, "gateway.qwenwork.cn", u.Host)
		require.Equal(t, "/algo/api/v2/service/pro/sse/agent_chat_generation", u.Path)
		require.Equal(t, int32(2), res.HeaderCount)
		require.Equal(t, "Bearer synthetic-token", res.Headers["Authorization"])
		require.Equal(t, "synthetic-cosy-key", res.Headers["Cosy-Key"])
		require.Equal(t, "SYNTHETIC_ENCODED_BODY", res.Body)
		require.Zero(t, inst.heap.activeCount(), "heap leaked on iteration %d", i)
	}

	// Negative wasm Result::Err path also leaves zero active heap objects.
	errInput := syntheticQwenSignInput(0)
	errInput.Body = "?ERR"
	_, err = inst.PrepareInfer(ctx, errInput)
	require.ErrorContains(t, err, "synthetic wasm error")
	require.Zero(t, inst.heap.activeCount())

	// Negative qodercontext_new error path also leaves zero active heap objects.
	_, err = inst.prepareNewContextOnly(ctx, "m", "2.5.2", "{bad-json", "{}")
	require.ErrorContains(t, err, "synthetic wasm error")
	require.Zero(t, inst.heap.activeCount())
}

func TestQwenWorkWasmPoolConcurrencyAndDefaultSize(t *testing.T) {
	expectedDefault := runtime.GOMAXPROCS(0)
	if expectedDefault > 8 {
		expectedDefault = 8
	}
	if expectedDefault < 1 {
		expectedDefault = 1
	}
	require.Equal(t, expectedDefault, defaultQwenWorkWasmPoolSize())

	ctx := context.Background()
	rt, err := newQwenWorkWasmRuntimeFromBytes(ctx, buildSyntheticQwenWorkWasm(syntheticWasmOpts{}))
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close(ctx)) }()

	pool, err := newQwenWorkInstancePool(ctx, rt, 0)
	require.NoError(t, err)
	require.Equal(t, expectedDefault, pool.size)
	require.NoError(t, pool.Close(ctx))

	pool, err = newQwenWorkInstancePool(ctx, rt, 8)
	require.NoError(t, err)
	defer func() { require.NoError(t, pool.Close(ctx)) }()

	const workers = 16
	const iters = 50
	var errs atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				res, err := pool.PrepareInfer(ctx, syntheticQwenSignInput(gid*100+i))
				if err != nil || res == nil || res.Body != "SYNTHETIC_ENCODED_BODY" {
					errs.Add(1)
				}
			}
		}(g)
	}
	wg.Wait()
	require.Zero(t, errs.Load())
	require.Zero(t, pool.MaxActiveHeapObjects())
}

func TestQwenWorkWasmPoolPanicTrapAndRebuildFailure(t *testing.T) {
	ctx := context.Background()
	rt, err := newQwenWorkWasmRuntimeFromBytes(ctx, buildSyntheticQwenWorkWasm(syntheticWasmOpts{}))
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close(ctx)) }()

	t.Run("panic_and_trap_discard_tainted_instance_and_rebuild", func(t *testing.T) {
		pool, err := newQwenWorkInstancePool(ctx, rt, 2)
		require.NoError(t, err)
		defer func() { require.NoError(t, pool.Close(ctx)) }()

		var creations atomic.Int32
		origNew := pool.newInstFn
		pool.newInstFn = func(c context.Context) (*qwenWorkWasmInstance, error) {
			creations.Add(1)
			return origNew(c)
		}

		// Trigger host panic via __wbg___wbindgen_throw ("!PANIC").
		panicIn := syntheticQwenSignInput(1)
		panicIn.Body = "!PANIC"
		_, err = pool.PrepareInfer(ctx, panicIn)
		require.ErrorContains(t, err, "panic")
		require.Equal(t, int32(1), creations.Load())

		// Trigger WASM unreachable trap ("#TRAP").
		trapIn := syntheticQwenSignInput(2)
		trapIn.Body = "#TRAP"
		_, err = pool.PrepareInfer(ctx, trapIn)
		require.Error(t, err)
		require.Equal(t, int32(2), creations.Load())

		// Pool remains fully healthy and serves subsequent calls.
		for i := 0; i < 6; i++ {
			res, err := pool.PrepareInfer(ctx, syntheticQwenSignInput(i))
			require.NoError(t, err)
			require.Equal(t, "SYNTHETIC_ENCODED_BODY", res.Body)
		}
	})

	t.Run("rebuild_failure_does_not_return_closed_instance", func(t *testing.T) {
		pool, err := newQwenWorkInstancePool(ctx, rt, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, pool.Close(ctx)) }()

		pool.mu.Lock()
		initialInst := pool.live[0]
		pool.mu.Unlock()

		var failRebuild atomic.Bool
		failRebuild.Store(true)
		origNew := pool.newInstFn
		pool.newInstFn = func(c context.Context) (*qwenWorkWasmInstance, error) {
			if failRebuild.Load() {
				return nil, errors.New("injected rebuild failure")
			}
			return origNew(c)
		}

		// Force trap on initial instance; rebuild fails so slot gets nil (not closed initialInst).
		trapIn := syntheticQwenSignInput(1)
		trapIn.Body = "#TRAP"
		_, err = pool.PrepareInfer(ctx, trapIn)
		require.Error(t, err)
		require.True(t, initialInst.isClosed(), "tainted instance must be closed")

		pool.mu.Lock()
		require.Empty(t, pool.live, "closed instance must not remain tracked in live list")
		pool.mu.Unlock()

		// Next call must see nil slot and attempt fresh instantiation (failing with injected error, never using closed instance).
		_, err = pool.PrepareInfer(ctx, syntheticQwenSignInput(2))
		require.ErrorContains(t, err, "injected rebuild failure")

		// Once instantiation recovers, the slot lazily refills and succeeds.
		failRebuild.Store(false)
		res, err := pool.PrepareInfer(ctx, syntheticQwenSignInput(3))
		require.NoError(t, err)
		require.Equal(t, "SYNTHETIC_ENCODED_BODY", res.Body)

		pool.mu.Lock()
		require.Len(t, pool.live, 1)
		require.NotSame(t, initialInst, pool.live[0])
		pool.mu.Unlock()
	})

	t.Run("business_error_reuses_instance_without_rebuild", func(t *testing.T) {
		pool, err := newQwenWorkInstancePool(ctx, rt, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, pool.Close(ctx)) }()

		pool.mu.Lock()
		initialInst := pool.live[0]
		pool.mu.Unlock()

		var creations atomic.Int32
		origNew := pool.newInstFn
		pool.newInstFn = func(c context.Context) (*qwenWorkWasmInstance, error) {
			creations.Add(1)
			return origNew(c)
		}

		errIn := syntheticQwenSignInput(1)
		errIn.Body = "?ERR"
		_, err = pool.PrepareInfer(ctx, errIn)
		require.ErrorContains(t, err, "synthetic wasm error")
		require.Zero(t, creations.Load(), "business error must not discard or rebuild instance")
		require.False(t, initialInst.isClosed())

		pool.mu.Lock()
		require.Len(t, pool.live, 1)
		require.Same(t, initialInst, pool.live[0])
		pool.mu.Unlock()

		res, err := pool.PrepareInfer(ctx, syntheticQwenSignInput(2))
		require.NoError(t, err)
		require.Equal(t, "SYNTHETIC_ENCODED_BODY", res.Body)
	})

	t.Run("closed_pool_and_timeout", func(t *testing.T) {
		pool, err := newQwenWorkInstancePool(ctx, rt, 1)
		require.NoError(t, err)
		pool.acquireTimeout = 30 * time.Millisecond

		// Hold the single slot to trigger acquire timeout.
		held := <-pool.slots
		_, err = pool.PrepareInfer(ctx, syntheticQwenSignInput(1))
		require.ErrorIs(t, err, context.DeadlineExceeded)
		pool.slots <- held

		require.NoError(t, pool.Close(ctx))
		_, err = pool.PrepareInfer(ctx, syntheticQwenSignInput(2))
		require.ErrorContains(t, err, "closed")
	})
}

func TestQwenWorkWasmDiscoveryAndURLValidation(t *testing.T) {
	dir := t.TempDir()
	validPath := filepath.Join(dir, "qoder_auth_wasm_bg.wasm")
	require.NoError(t, os.WriteFile(validPath, buildSyntheticQwenWorkWasm(syntheticWasmOpts{}), 0o600))

	meta, err := DiscoverQwenWorkWasm(validPath, "", "")
	require.NoError(t, err)
	require.Equal(t, validPath, meta.Path)
	require.Equal(t, defaultQwenWorkClientVersion, meta.ClientVersion)
	require.Equal(t, defaultQwenWorkReleaseVersion, meta.ReleaseVersion)
	require.Equal(t, "fallback", meta.VersionSource)
	require.Len(t, meta.SHA256, 64)

	t.Setenv("QWENWORK_WASM_PATH", validPath)
	meta, err = DiscoverQwenWorkWasm("", "2.6.0", "2.6.0-1")
	require.NoError(t, err)
	require.Equal(t, validPath, meta.Path)
	require.Equal(t, "2.6.0", meta.ClientVersion)
	require.Equal(t, "2.6.0-1", meta.ReleaseVersion)
	require.Equal(t, "config", meta.VersionSource)

	badMagicPath := filepath.Join(dir, "bad.wasm")
	require.NoError(t, os.WriteFile(badMagicPath, []byte("not-wasm-magic"), 0o600))
	_, err = DiscoverQwenWorkWasm(badMagicPath, "", "")
	require.ErrorContains(t, err, "magic")

	tooSmallPath := filepath.Join(dir, "tiny.wasm")
	require.NoError(t, os.WriteFile(tooSmallPath, []byte{0x00, 'a', 's', 'm'}, 0o600))
	_, err = DiscoverQwenWorkWasm(tooSmallPath, "", "")
	require.ErrorContains(t, err, "size")

	tooLargePath := filepath.Join(dir, "huge.wasm")
	f, err := os.Create(tooLargePath)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(maxQwenWorkWasmBytes+1))
	require.NoError(t, f.Close())
	_, err = DiscoverQwenWorkWasm(tooLargePath, "", "")
	require.ErrorContains(t, err, "size")

	missingPath := filepath.Join(dir, "missing.wasm")
	_, err = DiscoverQwenWorkWasm(missingPath, "", "")
	require.ErrorIs(t, err, os.ErrNotExist)

	// URL validation tests.
	require.NoError(t, validateQwenWorkSignedURL("https://gateway.qwenwork.cn/algo/api/v2/service/pro/sse/agent_chat_generation?Encode=1", "gateway.qwenwork.cn"))
	require.Error(t, validateQwenWorkSignedURL("http://gateway.qwenwork.cn/algo/api/v2/service/pro/sse/agent_chat_generation", "gateway.qwenwork.cn"))
	require.Error(t, validateQwenWorkSignedURL("https://evil.example/algo/api/v2/service/pro/sse/agent_chat_generation", "gateway.qwenwork.cn"))
	require.Error(t, validateQwenWorkSignedURL("https://gateway.qwenwork.cn/other/path", "gateway.qwenwork.cn"))
}

func TestQwenWorkSignerDryRunAndHotReload(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	wasmPath := filepath.Join(dir, "qoder_auth_wasm_bg.wasm")
	require.NoError(t, os.WriteFile(wasmPath, buildSyntheticQwenWorkWasm(syntheticWasmOpts{}), 0o600))

	signer, err := NewQwenWorkSigner(ctx, QwenWorkSignerConfig{
		WasmPath: wasmPath,
		PoolSize: 2,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, signer.Close(ctx)) }()

	st := signer.Status()
	require.Equal(t, QwenWorkWasmReady, st.Status)
	require.Equal(t, wasmPath, st.Path)

	res, err := signer.PrepareInfer(ctx, syntheticQwenSignInput(1))
	require.NoError(t, err)
	require.Equal(t, "SYNTHETIC_ENCODED_BODY", res.Body)

	// Replace with an ABI-broken WASM file and trigger hot reload check.
	now := time.Now().Add(10 * time.Second)
	signer.now = func() time.Time { return now }
	require.NoError(t, os.WriteFile(wasmPath, buildSyntheticQwenWorkWasm(syntheticWasmOpts{
		omitExport: "requestresult_url",
	}), 0o600))
	signer.MaybeReload(ctx)

	// Old valid pool is preserved when reload fails, while status records abi_mismatch.
	st = signer.Status()
	require.Equal(t, QwenWorkWasmABIMismatch, st.Status)
	require.Contains(t, st.MissingExports, "requestresult_url")

	res, err = signer.PrepareInfer(ctx, syntheticQwenSignInput(2))
	require.NoError(t, err)
	require.Equal(t, "SYNTHETIC_ENCODED_BODY", res.Body)
}

func TestQwenWorkSignerBestEffortReloadAndCheck(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	missingPath := filepath.Join(dir, "qoder_auth_wasm_bg.wasm")

	signer := newQwenWorkSignerBestEffort(ctx, QwenWorkSignerConfig{
		WasmPath: missingPath,
		PoolSize: 2,
	})
	defer func() { require.NoError(t, signer.Close(ctx)) }()

	st := signer.Status()
	require.Equal(t, QwenWorkWasmMissing, st.Status)
	_, err := signer.PrepareInfer(ctx, syntheticQwenSignInput(1))
	require.ErrorContains(t, err, "not initialized")

	// Installing valid WASM recovers on Reload or throttled MaybeReload.
	require.NoError(t, os.WriteFile(missingPath, buildSyntheticQwenWorkWasm(syntheticWasmOpts{}), 0o600))
	now := time.Now().Add(10 * time.Second)
	signer.now = func() time.Time { return now }
	signer.MaybeReload(ctx)

	st = signer.Status()
	require.Equal(t, QwenWorkWasmReady, st.Status)
	require.Equal(t, "fallback", st.VersionSource)
	res, err := signer.PrepareInfer(ctx, syntheticQwenSignInput(2))
	require.NoError(t, err)
	require.Equal(t, "SYNTHETIC_ENCODED_BODY", res.Body)

	// One-shot CheckQwenWorkWasm validates an override path without mutating active signer.
	badPath := filepath.Join(dir, "broken.wasm")
	require.NoError(t, os.WriteFile(badPath, buildSyntheticQwenWorkWasm(syntheticWasmOpts{omitExport: "requestresult_body"}), 0o600))
	checkSt := CheckQwenWorkWasm(ctx, QwenWorkSignerConfig{WasmPath: badPath})
	require.Equal(t, QwenWorkWasmABIMismatch, checkSt.Status)
	require.Contains(t, checkSt.MissingExports, "requestresult_body")
	require.Equal(t, QwenWorkWasmReady, signer.Status().Status)

	// Explicit Reload picks up new config/versions.
	reloadSt := signer.Reload(ctx)
	require.Equal(t, QwenWorkWasmReady, reloadSt.Status)
}

func TestQwenWorkEndpointBaseURLSemantics(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	wasmPath := filepath.Join(dir, "qoder_auth_wasm_bg.wasm")
	require.NoError(t, os.WriteFile(wasmPath, buildSyntheticQwenWorkWasm(syntheticWasmOpts{}), 0o600))

	// Default SkipDryRun=false must succeed when dry-run passes the base URL.
	signer, err := NewQwenWorkSigner(ctx, QwenWorkSignerConfig{
		WasmPath: wasmPath,
		PoolSize: 2,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, signer.Close(ctx)) }()

	// Empty Endpoint defaults to the gateway base URL ("https://" + GatewayHost).
	in := syntheticQwenSignInput(1)
	in.Endpoint = ""
	res, err := signer.PrepareInfer(ctx, in)
	require.NoError(t, err)
	require.Equal(t, "https://gateway.qwenwork.cn/algo/api/v2/service/pro/sse/agent_chat_generation?FetchKeys=llm_model_result&AgentId=agent_common&Encode=1", res.URL)

	// Passing a path instead of a base URL yields an empty URL from WASM and fails validation.
	in.Endpoint = qwenWorkExpectedInferPath
	_, err = signer.PrepareInfer(ctx, in)
	require.ErrorContains(t, err, "must be https")
}

func TestQwenWorkRealWasmSmoke(t *testing.T) {
	if os.Getenv("QWENWORK_REAL_WASM_SMOKE") != "1" {
		t.Skip("set QWENWORK_REAL_WASM_SMOKE=1 to run against local QwenWorkCN WASM")
	}

	meta, err := DiscoverQwenWorkWasm("", "", "")
	if errors.Is(err, os.ErrNotExist) {
		t.Skipf("local QwenWorkCN WASM not present: %v", err)
	}
	require.NoError(t, err)

	ctx := context.Background()
	signer, err := NewQwenWorkSigner(ctx, QwenWorkSignerConfig{
		WasmPath: meta.Path,
		PoolSize: 2,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, signer.Close(ctx)) }()

	st := signer.Status()
	require.Equal(t, QwenWorkWasmReady, st.Status)

	// Default empty endpoint (falls back to base URL) and explicit base URL must both sign cleanly.
	for _, ep := range []string{"", "https://gateway.qwenwork.cn"} {
		in := syntheticQwenSignInput(1)
		in.Endpoint = ep
		res, err := signer.PrepareInfer(ctx, in)
		require.NoError(t, err, "endpoint=%q", ep)

		u, err := url.Parse(res.URL)
		require.NoError(t, err)
		require.Equal(t, "https", u.Scheme)
		require.Equal(t, "gateway.qwenwork.cn", u.Host)
		require.Equal(t, qwenWorkExpectedInferPath, u.Path)
		require.NotEmpty(t, res.Headers)
		require.Equal(t, int32(len(res.Headers)), res.HeaderCount)
		require.NotEmpty(t, res.Body)
	}
}
