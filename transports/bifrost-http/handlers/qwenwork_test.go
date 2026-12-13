package handlers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/localaccount"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/integrations"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type qwenTestAccount struct {
	cfg *schemas.ProviderConfig
}

func (a qwenTestAccount) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	return []schemas.ModelProvider{schemas.QwenWork}, nil
}

func (a qwenTestAccount) GetKeysForProvider(context.Context, schemas.ModelProvider) ([]schemas.Key, error) {
	return nil, nil
}

func (a qwenTestAccount) GetConfigForProvider(provider schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	if provider == schemas.QwenWork {
		return a.cfg, nil
	}
	return nil, nil
}

func (a qwenTestAccount) GetConfiguredMCPClients() ([]string, error) { return nil, nil }
func (a qwenTestAccount) GetConfigForMCPClient(string) (*schemas.MCPClientConfig, error) {
	return nil, nil
}
func (a qwenTestAccount) GetConfigForMCPClientByName(string) (*schemas.MCPClientConfig, error) {
	return nil, nil
}

func buildHandlerTestQwenWasm() []byte {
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
		mod, name string
		typeIdx   uint32
	}
	var imports []impEntry
	impIdx := make(map[string]uint32, len(importSpecs))
	for _, sp := range importSpecs {
		impIdx[sp.name] = uint32(len(imports))
		imports = append(imports, impEntry{mod: "./qoder_auth_wasm_bg.js", name: sp.name, typeIdx: internSig(sp.sig)})
	}

	var dataBuf bytes.Buffer
	addStr := func(s string) (uint32, uint32) {
		off := uint32(4096 + dataBuf.Len())
		dataBuf.WriteString(s)
		return off, uint32(len(s))
	}
	authOff, authLen := addStr(`{"encrypt_user_info":"enc","key":"k"}`)
	urlOff, urlLen := addStr(`https://gateway.qwenwork.cn/algo/api/v2/service/pro/sse/agent_chat_generation?FetchKeys=llm_model_result&AgentId=agent_common&Encode=1`)
	bodyOff, bodyLen := addStr(`SYNTHETIC_ENCODED_BODY`)
	kAuthOff, kAuthLen := addStr(`Authorization`)
	vAuthOff, vAuthLen := addStr(`Bearer synthetic-cosy-jwt`)
	kKeyOff, kKeyLen := addStr(`Cosy-Key`)
	vKeyOff, vKeyLen := addStr(`synthetic-cosy-key-secret`)

	u32LE := func(v uint32) []byte { var b [4]byte; binary.LittleEndian.PutUint32(b[:], v); return b[:] }
	var uleb func(*bytes.Buffer, uint32)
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
	sleb := func(buf *bytes.Buffer, v int32) {
		for {
			b := byte(v & 0x7f)
			v >>= 7
			if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
				buf.WriteByte(b)
				break
			}
			buf.WriteByte(b | 0x80)
		}
	}
	writeStr := func(buf *bytes.Buffer, s string) { uleb(buf, uint32(len(s))); buf.WriteString(s) }
	writeSec := func(out *bytes.Buffer, id byte, payload []byte) {
		out.WriteByte(id)
		uleb(out, uint32(len(payload)))
		out.Write(payload)
	}
	localGet := func(b *bytes.Buffer, idx uint32) { b.WriteByte(0x20); uleb(b, idx) }
	i32Const := func(b *bytes.Buffer, v int32) { b.WriteByte(0x41); sleb(b, v) }
	i32Store := func(b *bytes.Buffer, off uint32) { b.WriteByte(0x36); uleb(b, 2); uleb(b, off) }
	callFn := func(b *bytes.Buffer, idx uint32) { b.WriteByte(0x10); uleb(b, idx) }

	exportSpecs := []struct {
		name   string
		sig    funcSig
		locals []byte
		body   func(b *bytes.Buffer, fnBase uint32)
	}{
		{"__wbindgen_add_to_stack_pointer", funcSig{[]byte{vtI32}, []byte{vtI32}}, nil, func(b *bytes.Buffer, _ uint32) {
			b.WriteByte(0x23)
			uleb(b, 0)
			localGet(b, 0)
			b.WriteByte(0x6a)
			b.WriteByte(0x24)
			uleb(b, 0)
			b.WriteByte(0x23)
			uleb(b, 0)
		}},
		{"__wbindgen_export", funcSig{[]byte{vtI32}, nil}, nil, func(b *bytes.Buffer, _ uint32) {
			localGet(b, 0)
			callFn(b, impIdx["__wbindgen_object_drop_ref"])
		}},
		{"__wbindgen_export2", funcSig{[]byte{vtI32, vtI32}, []byte{vtI32}}, []byte{vtI32}, func(b *bytes.Buffer, _ uint32) {
			b.WriteByte(0x23)
			uleb(b, 1)
			b.WriteByte(0x22)
			uleb(b, 2)
			localGet(b, 0)
			b.WriteByte(0x6a)
			b.WriteByte(0x24)
			uleb(b, 1)
			localGet(b, 2)
		}},
		{"__wbindgen_export3", funcSig{[]byte{vtI32, vtI32, vtI32, vtI32}, []byte{vtI32}}, nil, func(b *bytes.Buffer, _ uint32) {
			localGet(b, 0)
		}},
		{"__wbindgen_export4", funcSig{[]byte{vtI32, vtI32, vtI32}, nil}, nil, func(*bytes.Buffer, uint32) {}},
		{"generate_runtime_auth_fields", funcSig{[]byte{vtI32, vtI32, vtI32}, nil}, []byte{vtI32}, func(b *bytes.Buffer, base uint32) {
			i32Const(b, int32(authLen))
			i32Const(b, 1)
			callFn(b, base+2)
			b.WriteByte(0x22)
			uleb(b, 3)
			i32Const(b, int32(authOff))
			i32Const(b, int32(authLen))
			b.Write([]byte{0xfc, 0x0a, 0x00, 0x00})
			localGet(b, 0)
			localGet(b, 3)
			i32Store(b, 0)
			localGet(b, 0)
			i32Const(b, int32(authLen))
			i32Store(b, 4)
			localGet(b, 0)
			i32Const(b, 0)
			i32Store(b, 8)
			localGet(b, 0)
			i32Const(b, 0)
			i32Store(b, 12)
		}},
		{"qodercontext_new", funcSig{[]byte{vtI32, vtI32, vtI32, vtI32, vtI32, vtI32, vtI32, vtI32, vtI32}, nil}, nil, func(b *bytes.Buffer, _ uint32) {
			localGet(b, 0)
			i32Const(b, 1)
			i32Store(b, 0)
			localGet(b, 0)
			i32Const(b, 0)
			i32Store(b, 4)
			localGet(b, 0)
			i32Const(b, 0)
			i32Store(b, 8)
		}},
		{"__wbg_qodercontext_free", funcSig{[]byte{vtI32, vtI32}, nil}, nil, func(*bytes.Buffer, uint32) {}},
		{"qodercontext_prepareInferRequest", funcSig{[]byte{vtI32, vtI32, vtI32, vtI32, vtI32, vtI32, vtI32, vtI32, vtI32, vtI32}, nil}, nil, func(b *bytes.Buffer, _ uint32) {
			localGet(b, 0)
			i32Const(b, 2)
			i32Store(b, 0)
			localGet(b, 0)
			i32Const(b, 0)
			i32Store(b, 4)
			localGet(b, 0)
			i32Const(b, 0)
			i32Store(b, 8)
		}},
		{"__wbg_requestresult_free", funcSig{[]byte{vtI32, vtI32}, nil}, nil, func(*bytes.Buffer, uint32) {}},
		{"requestresult_headers", funcSig{[]byte{vtI32}, []byte{vtI32}}, []byte{vtI32}, func(b *bytes.Buffer, _ uint32) {
			callFn(b, impIdx["__wbg_new_99cabae501c0a8a0"])
			b.WriteByte(0x21)
			uleb(b, 1)
			localGet(b, 1)
			i32Const(b, int32(kAuthOff))
			i32Const(b, int32(kAuthLen))
			callFn(b, impIdx["__wbindgen_cast_0000000000000002"])
			i32Const(b, int32(vAuthOff))
			i32Const(b, int32(vAuthLen))
			callFn(b, impIdx["__wbindgen_cast_0000000000000002"])
			callFn(b, impIdx["__wbg_set_08463b1df38a7e29"])
			callFn(b, impIdx["__wbindgen_object_drop_ref"])
			localGet(b, 1)
			i32Const(b, int32(kKeyOff))
			i32Const(b, int32(kKeyLen))
			callFn(b, impIdx["__wbindgen_cast_0000000000000002"])
			i32Const(b, int32(vKeyOff))
			i32Const(b, int32(vKeyLen))
			callFn(b, impIdx["__wbindgen_cast_0000000000000002"])
			callFn(b, impIdx["__wbg_set_08463b1df38a7e29"])
			callFn(b, impIdx["__wbindgen_object_drop_ref"])
			localGet(b, 1)
		}},
		{"requestresult_headerCount", funcSig{[]byte{vtI32}, []byte{vtI32}}, nil, func(b *bytes.Buffer, _ uint32) {
			i32Const(b, 2)
		}},
		{"requestresult_url", funcSig{[]byte{vtI32, vtI32}, nil}, []byte{vtI32}, func(b *bytes.Buffer, base uint32) {
			i32Const(b, int32(urlLen))
			i32Const(b, 1)
			callFn(b, base+2)
			b.WriteByte(0x22)
			uleb(b, 2)
			i32Const(b, int32(urlOff))
			i32Const(b, int32(urlLen))
			b.Write([]byte{0xfc, 0x0a, 0x00, 0x00})
			localGet(b, 0)
			localGet(b, 2)
			i32Store(b, 0)
			localGet(b, 0)
			i32Const(b, int32(urlLen))
			i32Store(b, 4)
		}},
		{"requestresult_body", funcSig{[]byte{vtI32, vtI32}, nil}, []byte{vtI32}, func(b *bytes.Buffer, base uint32) {
			i32Const(b, int32(bodyLen))
			i32Const(b, 1)
			callFn(b, base+2)
			b.WriteByte(0x22)
			uleb(b, 2)
			i32Const(b, int32(bodyOff))
			i32Const(b, int32(bodyLen))
			b.Write([]byte{0xfc, 0x0a, 0x00, 0x00})
			localGet(b, 0)
			localGet(b, 2)
			i32Store(b, 0)
			localGet(b, 0)
			i32Const(b, int32(bodyLen))
			i32Store(b, 4)
		}},
	}
	expTypes := make([]uint32, len(exportSpecs))
	for i, sp := range exportSpecs {
		expTypes[i] = internSig(sp.sig)
	}
	fnBase := uint32(len(imports))

	var out bytes.Buffer
	out.Write([]byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00})

	var typeSec bytes.Buffer
	uleb(&typeSec, uint32(len(types)))
	for _, sg := range types {
		typeSec.WriteByte(0x60)
		uleb(&typeSec, uint32(len(sg.params)))
		typeSec.Write(sg.params)
		uleb(&typeSec, uint32(len(sg.results)))
		typeSec.Write(sg.results)
	}
	writeSec(&out, 1, typeSec.Bytes())

	var impSec bytes.Buffer
	uleb(&impSec, uint32(len(imports)))
	for _, imp := range imports {
		writeStr(&impSec, imp.mod)
		writeStr(&impSec, imp.name)
		impSec.WriteByte(0x00)
		uleb(&impSec, imp.typeIdx)
	}
	writeSec(&out, 2, impSec.Bytes())

	var fnSec bytes.Buffer
	uleb(&fnSec, uint32(len(expTypes)))
	for _, tid := range expTypes {
		uleb(&fnSec, tid)
	}
	writeSec(&out, 3, fnSec.Bytes())

	var memSec bytes.Buffer
	memSec.WriteByte(1)
	memSec.WriteByte(0x00)
	uleb(&memSec, 2)
	writeSec(&out, 5, memSec.Bytes())

	var globSec bytes.Buffer
	uleb(&globSec, 2)
	globSec.Write([]byte{vtI32, 0x01, 0x41})
	sleb(&globSec, 65536)
	globSec.WriteByte(0x0b)
	globSec.Write([]byte{vtI32, 0x01, 0x41})
	sleb(&globSec, 8192)
	globSec.WriteByte(0x0b)
	writeSec(&out, 6, globSec.Bytes())

	var expSec bytes.Buffer
	uleb(&expSec, uint32(1+len(exportSpecs)))
	writeStr(&expSec, "memory")
	expSec.WriteByte(0x02)
	uleb(&expSec, 0)
	for i, sp := range exportSpecs {
		writeStr(&expSec, sp.name)
		expSec.WriteByte(0x00)
		uleb(&expSec, fnBase+uint32(i))
	}
	writeSec(&out, 7, expSec.Bytes())

	var codeSec bytes.Buffer
	uleb(&codeSec, uint32(len(exportSpecs)))
	for _, sp := range exportSpecs {
		var body bytes.Buffer
		if len(sp.locals) == 0 {
			uleb(&body, 0)
		} else {
			uleb(&body, uint32(len(sp.locals)))
			for _, lt := range sp.locals {
				uleb(&body, 1)
				body.WriteByte(lt)
			}
		}
		sp.body(&body, fnBase)
		body.WriteByte(0x0b)
		uleb(&codeSec, uint32(body.Len()))
		codeSec.Write(body.Bytes())
	}
	writeSec(&out, 10, codeSec.Bytes())

	var dataSec bytes.Buffer
	uleb(&dataSec, 1)
	dataSec.WriteByte(0x00)
	i32Const(&dataSec, 4096)
	dataSec.WriteByte(0x0b)
	uleb(&dataSec, uint32(dataBuf.Len()))
	dataSec.Write(dataBuf.Bytes())
	writeSec(&out, 11, dataSec.Bytes())
	_ = u32LE
	return out.Bytes()
}

func makeHandlerTestJWT(claims map[string]any) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadBytes, _ := json.Marshal(claims)
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return hdr + "." + payload + ".sig"
}

func TestQwenWorkEndToEndRoutesAndIntegrations(t *testing.T) {
	SetLogger(&mockLogger{})

	var refreshCalls atomic.Int32
	var force401Once atomic.Bool
	var pollStep atomic.Int32
	var checkinBodyLen atomic.Int64

	initialTok := makeHandlerTestJWT(map[string]any{"sub": "u-e2e-1", "email": "dev@example.com", "exp": time.Now().Add(time.Hour).Unix()})
	refreshedTok := makeHandlerTestJWT(map[string]any{"sub": "u-e2e-1", "email": "dev@example.com", "exp": time.Now().Add(2 * time.Hour).Unix()})
	refreshSecret := "ory_rt_handler_secret_1"

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/deviceToken/poll":
			if pollStep.Add(1) == 1 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			fmt.Fprintf(w, `{"token":%q,"refresh_token":%q,"expires_at":"2027-01-01T00:00:00Z","code_challenge_method":"S256"}`, initialTok, refreshSecret)
		case "/api/v1/deviceToken/refresh":
			refreshCalls.Add(1)
			time.Sleep(30 * time.Millisecond)
			fmt.Fprintf(w, `{"device_token":%q,"refresh_token":"ory_rt_handler_secret_2","expires_in":7200}`, refreshedTok)
		case "/api/v1/adapter/user/account-context":
			fmt.Fprint(w, `{"code":"ok","data":{"user":{"id":"u-e2e-1","email":"dev@example.com"},"plan":{"name":"Pro"}}}`)
		case "/api/v1/adapter/user/balance":
			fmt.Fprint(w, `{"available":500,"used":100,"total":600}`)
		case "/api/v1/adapter/user/wallets":
			fmt.Fprint(w, `{"wallets":[{"id":"w1","kind":"monthly","balance":500,"valid_to":1800000000}]}`)
		case "/api/v1/adapter/user/daily-credit-notice/claim":
			b, _ := io.ReadAll(r.Body)
			checkinBodyLen.Store(int64(len(b)))
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, "404 page not found")
		case "/algo/api/v2/service/pro/sse/agent_chat_generation":
			if force401Once.Load() {
				authHdr := r.Header.Get("Authorization")
				if strings.Contains(authHdr, initialTok) || authHdr == "Bearer synthetic-cosy-jwt" {
					// Note: synthetic WASM sets Authorization to Bearer synthetic-cosy-jwt; simulate 401 until refresh runs once.
					if refreshCalls.Load() == 0 {
						w.WriteHeader(http.StatusUnauthorized)
						fmt.Fprint(w, `{"message":"expired"}`)
						return
					}
				}
			}
			modelHdr := r.Header.Get("X-Model-Key")
			if modelHdr == "qwork-ultimate" {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"message":"plan restricted"}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"body\":{\"id\":\"q-http-1\",\"model\":\"flash\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello \"},\"finish_reason\":null}]}}\n\n")
			fmt.Fprint(w, "data: {\"body\":{\"id\":\"q-http-1\",\"model\":\"flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"world\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":2,\"total_tokens\":6}}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	dir := t.TempDir()
	wasmPath := filepath.Join(dir, "qoder_auth_wasm_bg.wasm")
	require.NoError(t, os.WriteFile(wasmPath, buildHandlerTestQwenWasm(), 0o600))

	providerCfg := &schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{
			BaseURL:                        upstream.URL,
			AllowPrivateNetwork:            true,
			DefaultRequestTimeoutInSeconds: 5,
			StreamIdleTimeoutInSeconds:     5,
		},
		ConcurrencyAndBufferSize: schemas.DefaultConcurrencyAndBufferSize,
		LocalAccountConfig: &schemas.LocalAccountConfig{
			DataDir:      filepath.Join(dir, "accounts-data"),
			WasmPath:     wasmPath,
			WasmPoolSize: 2,
		},
	}

	live := liveStoreForTest(t)
	require.NoError(t, live.LoadRecords(context.Background(), []livestore.Record{
		livestore.Rec(live.Collections.Providers, &registry.Provider{
			Name: schemas.QwenWork,
			Config: configstore.ProviderConfig{
				NetworkConfig:            &providerCfg.NetworkConfig,
				ConcurrencyAndBufferSize: &providerCfg.ConcurrencyAndBufferSize,
				LocalAccountConfig:       providerCfg.LocalAccountConfig,
			},
		}),
	}))
	cfg := &lib.Config{LiveStore: live}

	client, err := bifrost.Init(context.Background(), schemas.BifrostConfig{
		Account: qwenTestAccount{cfg: providerCfg},
		Logger:  bifrost.NewDefaultLogger(schemas.LogLevelError),
	})
	require.NoError(t, err)
	defer client.Shutdown()

	r := router.New()
	providerHandler, err := NewProviderHandler(&mockProviderManager{}, cfg, client)
	require.NoError(t, err)
	providerHandler.RegisterRoutes(r)
	integrations.NewOpenAIRouter(client, cfg, nil, &mockLogger{}).RegisterRoutes(r)
	integrations.NewAnthropicRouter(client, cfg, nil, &mockLogger{}).RegisterRoutes(r)

	callHTTP := func(method, uri, remote, origin, site string, body []byte) *fasthttp.RequestCtx {
		var ctx fasthttp.RequestCtx
		var req fasthttp.Request
		req.SetRequestURI("http://127.0.0.1:8080" + uri)
		req.Header.SetMethod(method)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if site != "" {
			req.Header.Set("Sec-Fetch-Site", site)
		}
		if body != nil {
			req.Header.SetContentType("application/json")
			req.SetBody(body)
		}
		ctx.Init(&req, &net.TCPAddr{IP: net.ParseIP(remote), Port: 12345}, nil)
		r.Handler(&ctx)
		return &ctx
	}
	assertNoSecrets := func(raw []byte) {
		s := string(raw)
		require.NotContains(t, s, initialTok)
		require.NotContains(t, s, refreshedTok)
		require.NotContains(t, s, refreshSecret)
		require.NotContains(t, s, "synthetic-cosy-key-secret")
		require.NotContains(t, s, "redeem")
	}

	// 1. localAccountRequest blocks non-loopback and cross-origin on management & addProvider routes.
	for _, route := range []struct{ method, path string }{
		{"GET", "/api/providers/qwenwork/account"},
		{"POST", "/api/providers/qwenwork/account/login"},
		{"POST", "/api/providers/qwenwork/account/login/poll"},
		{"POST", "/api/providers/qwenwork/account/import"},
		{"POST", "/api/providers/qwenwork/account/models/probe"},
		{"POST", "/api/providers/qwenwork/account/fingerprint/rotate"},
		{"POST", "/api/providers/qwenwork/account/wasm/check"},
		{"POST", "/api/providers"},
	} {
		var b []byte
		if route.path == "/api/providers" {
			b = []byte(`{"provider":"qwenwork"}`)
		}
		remoteCtx := callHTTP(route.method, route.path, "192.0.2.10", "", "", b)
		require.Equal(t, fasthttp.StatusForbidden, remoteCtx.Response.StatusCode(), route.path)

		crossCtx := callHTTP(route.method, route.path, "127.0.0.1", "https://evil.test", "cross-site", b)
		require.Equal(t, fasthttp.StatusForbidden, crossCtx.Response.StatusCode(), route.path)
	}

	// 2. Redeem route must not exist.
	redeemCtx := callHTTP("POST", "/api/providers/qwenwork/account/redeem", "127.0.0.1", "", "", []byte(`{"code":"ABC"}`))
	require.NotEqual(t, fasthttp.StatusOK, redeemCtx.Response.StatusCode())

	// 3. PKCE login + poll (pending -> completed).
	loginCtx := callHTTP("POST", "/api/providers/qwenwork/account/login", "127.0.0.1", "", "", []byte(`{"origin":"prod"}`))
	require.Equal(t, fasthttp.StatusOK, loginCtx.Response.StatusCode(), string(loginCtx.Response.Body()))
	var loginStart localaccount.LoginStart
	require.NoError(t, json.Unmarshal(loginCtx.Response.Body(), &loginStart))
	require.NotEmpty(t, loginStart.SessionID)
	assertNoSecrets(loginCtx.Response.Body())

	poll1Ctx := callHTTP("POST", "/api/providers/qwenwork/account/login/poll", "127.0.0.1", "", "", []byte(fmt.Sprintf(`{"session_id":%q}`, loginStart.SessionID)))
	require.Equal(t, fasthttp.StatusOK, poll1Ctx.Response.StatusCode())
	var poll1 localaccount.QwenWorkLoginPollResult
	require.NoError(t, json.Unmarshal(poll1Ctx.Response.Body(), &poll1))
	require.Equal(t, "pending", poll1.Status)

	poll2Ctx := callHTTP("POST", "/api/providers/qwenwork/account/login/poll", "127.0.0.1", "", "", []byte(fmt.Sprintf(`{"session_id":%q}`, loginStart.SessionID)))
	require.Equal(t, fasthttp.StatusOK, poll2Ctx.Response.StatusCode())
	var poll2 localaccount.QwenWorkLoginPollResult
	require.NoError(t, json.Unmarshal(poll2Ctx.Response.Body(), &poll2))
	require.Equal(t, "completed", poll2.Status)
	require.True(t, poll2.Account.Connected)
	assertNoSecrets(poll2Ctx.Response.Body())

	// 4. Credits, daily claim 404 unsupported (keeps token valid), fingerprint rotate, wasm check, models probe.
	credCtx := callHTTP("POST", "/api/providers/qwenwork/account/credits", "127.0.0.1", "", "", nil)
	require.Equal(t, fasthttp.StatusOK, credCtx.Response.StatusCode())
	assertNoSecrets(credCtx.Response.Body())

	checkinCtx := callHTTP("POST", "/api/providers/qwenwork/account/checkin", "127.0.0.1", "", "", nil)
	require.Equal(t, fasthttp.StatusOK, checkinCtx.Response.StatusCode(), string(checkinCtx.Response.Body()))
	var checkinSt localaccount.AccountStatus
	require.NoError(t, json.Unmarshal(checkinCtx.Response.Body(), &checkinSt))
	require.Zero(t, checkinBodyLen.Load())
	require.True(t, checkinSt.Connected)
	require.NotNil(t, checkinSt.Checkin)
	require.True(t, checkinSt.Checkin.Unsupported)

	rotCtx := callHTTP("POST", "/api/providers/qwenwork/account/fingerprint/rotate", "127.0.0.1", "", "", nil)
	require.Equal(t, fasthttp.StatusOK, rotCtx.Response.StatusCode())
	assertNoSecrets(rotCtx.Response.Body())

	wasmCtx := callHTTP("POST", "/api/providers/qwenwork/account/wasm/check", "127.0.0.1", "", "", nil)
	require.Equal(t, fasthttp.StatusOK, wasmCtx.Response.StatusCode())
	var wasmSt localaccount.QwenWorkWasmStatus
	require.NoError(t, json.Unmarshal(wasmCtx.Response.Body(), &wasmSt))
	require.Equal(t, localaccount.QwenWorkWasmReady, wasmSt.Status)

	probeCtx := callHTTP("POST", "/api/providers/qwenwork/account/models/probe", "127.0.0.1", "", "", []byte(`{"models":["flash","qwork-ultimate"]}`))
	require.Equal(t, fasthttp.StatusOK, probeCtx.Response.StatusCode(), string(probeCtx.Response.Body()))
	assertNoSecrets(probeCtx.Response.Body())

	// 5. OpenAI Chat (non-stream & stream), OpenAI Responses (non-stream & stream), Anthropic Messages (non-stream & stream).
	chatNonStream := callHTTP("POST", "/openai/v1/chat/completions", "127.0.0.1", "", "", []byte(`{"model":"qwenwork/flash","messages":[{"role":"user","content":"hi"}]}`))
	require.Equal(t, fasthttp.StatusOK, chatNonStream.Response.StatusCode(), string(chatNonStream.Response.Body()))
	require.Contains(t, string(chatNonStream.Response.Body()), "hello world")

	chatStream := callHTTP("POST", "/openai/v1/chat/completions", "127.0.0.1", "", "", []byte(`{"model":"qwenwork/flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	require.Equal(t, fasthttp.StatusOK, chatStream.Response.StatusCode(), string(chatStream.Response.Body()))
	require.Contains(t, string(chatStream.Response.Body()), "hello ")
	require.Contains(t, string(chatStream.Response.Body()), "[DONE]")

	respNonStream := callHTTP("POST", "/openai/v1/responses", "127.0.0.1", "", "", []byte(`{"model":"qwenwork/flash","input":"hi"}`))
	require.Equal(t, fasthttp.StatusOK, respNonStream.Response.StatusCode(), string(respNonStream.Response.Body()))
	require.Contains(t, string(respNonStream.Response.Body()), "hello world")

	respStream := callHTTP("POST", "/openai/v1/responses", "127.0.0.1", "", "", []byte(`{"model":"qwenwork/flash","stream":true,"input":"hi"}`))
	require.Equal(t, fasthttp.StatusOK, respStream.Response.StatusCode(), string(respStream.Response.Body()))
	require.Contains(t, string(respStream.Response.Body()), "response.completed")

	anthNonStream := callHTTP("POST", "/anthropic/v1/messages", "127.0.0.1", "", "", []byte(`{"model":"qwenwork/flash","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
	require.Equal(t, fasthttp.StatusOK, anthNonStream.Response.StatusCode(), string(anthNonStream.Response.Body()))
	require.Contains(t, string(anthNonStream.Response.Body()), "hello world")

	anthStream := callHTTP("POST", "/anthropic/v1/messages", "127.0.0.1", "", "", []byte(`{"model":"qwenwork/flash","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	require.Equal(t, fasthttp.StatusOK, anthStream.Response.StatusCode(), string(anthStream.Response.Body()))
	require.Contains(t, string(anthStream.Response.Body()), "message_stop")

	// 6. 10 concurrent 401 responses trigger exactly 1 singleflight refresh call.
	force401Once.Store(true)
	var wg sync.WaitGroup
	codes := make([]int, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c := callHTTP("POST", "/openai/v1/chat/completions", "127.0.0.1", "", "", []byte(`{"model":"qwenwork/flash","messages":[{"role":"user","content":"concurrent"}]}`))
			codes[idx] = c.Response.StatusCode()
		}(i)
	}
	wg.Wait()
	force401Once.Store(false)
	for i := 0; i < 10; i++ {
		require.Equal(t, fasthttp.StatusOK, codes[i])
	}
	require.Equal(t, int32(1), refreshCalls.Load())

	// 7. Manual import + DELETE disconnect.
	impCtx := callHTTP("POST", "/api/providers/qwenwork/account/import", "127.0.0.1", "", "", []byte(fmt.Sprintf(`{"access_token":%q,"refresh_token":%q}`, initialTok, refreshSecret)))
	require.Equal(t, fasthttp.StatusOK, impCtx.Response.StatusCode(), string(impCtx.Response.Body()))
	assertNoSecrets(impCtx.Response.Body())

	delCtx := callHTTP("DELETE", "/api/providers/qwenwork/account", "127.0.0.1", "", "", nil)
	require.Equal(t, fasthttp.StatusOK, delCtx.Response.StatusCode())
	var delSt localaccount.AccountStatus
	require.NoError(t, json.Unmarshal(delCtx.Response.Body(), &delSt))
	require.False(t, delSt.Connected)
}
