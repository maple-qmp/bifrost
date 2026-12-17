package localaccount

// Doubao Work image upload: prepare -> ImageX ApplyImageUpload (SigV4) ->
// binary upload -> CommitImageUpload -> register against the account. Hosts
// returned by the upstream are allowlisted before any credential-bearing
// request is sent to them (SSRF guard).
//
// Protocol reference: miaocell/magpie-doubao-work-auth (MIT) and
// yyydsz/doubao2api (MIT).

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

const doubaoMaxImageBytes = 20 * 1024 * 1024

type doubaoImageData struct {
	data   []byte
	format string
	mime   string
}

func sniffDoubaoImage(data []byte) (format, mime string, ok bool) {
	switch {
	case len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		return "png", "image/png", true
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return "jpeg", "image/jpeg", true
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "webp", "image/webp", true
	case len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a"):
		return "gif", "image/gif", true
	}
	return "", "", false
}

func loadDoubaoImage(ctx context.Context, source string) (*doubaoImageData, error) {
	var data []byte
	switch {
	case strings.HasPrefix(source, "data:"):
		comma := strings.Index(source, ",")
		if comma < 0 {
			return nil, &doubaoError{status: 400, code: "invalid_image", message: "图片 data URI 不完整"}
		}
		meta := source[5:comma]
		if !strings.Contains(meta, ";base64") {
			return nil, &doubaoError{status: 400, code: "invalid_image", message: "图片 data URI 必须是 base64 编码"}
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(source[comma+1:]))
		if err != nil {
			return nil, &doubaoError{status: 400, code: "invalid_image", message: "图片 base64 解码失败"}
		}
		data = decoded
	case strings.HasPrefix(source, "https://") || strings.HasPrefix(source, "http://"):
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
		if err != nil {
			return nil, &doubaoError{status: 400, code: "invalid_image", message: "图片 URL 无效"}
		}
		client := &http.Client{Timeout: 30 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			return nil, &doubaoError{status: 400, code: "invalid_image", message: "图片下载失败"}
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, &doubaoError{status: 400, code: "invalid_image",
				message: fmt.Sprintf("图片下载失败（HTTP %d）", resp.StatusCode)}
		}
		data, err = io.ReadAll(io.LimitReader(resp.Body, doubaoMaxImageBytes+1))
		if err != nil {
			return nil, &doubaoError{status: 400, code: "invalid_image", message: "图片下载失败"}
		}
	default:
		return nil, &doubaoError{status: 400, code: "invalid_image",
			message: "豆包图片只支持 data: base64 或 http(s) URL"}
	}
	if len(data) == 0 {
		return nil, &doubaoError{status: 400, code: "invalid_image", message: "图片为空"}
	}
	if len(data) > doubaoMaxImageBytes {
		return nil, &doubaoError{status: 400, code: "invalid_image", message: "图片超过 20MB 上限"}
	}
	format, mime, ok := sniffDoubaoImage(data)
	if !ok {
		return nil, &doubaoError{status: 400, code: "invalid_image",
			message: "只支持 PNG、JPEG、WebP、GIF 图片"}
	}
	return &doubaoImageData{data: data, format: format, mime: mime}, nil
}

func doubaoUploadHostAllowed(host string) bool {
	return host == "imagex.bytedanceapi.com" || host == "imagex.volcengineapi.com"
}

func doubaoStorageHostAllowed(host string) bool {
	for _, suffix := range []string{".snssdk.com", ".byteimg.com", ".volces.com"} {
		if strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
			return true
		}
	}
	return false
}

// sigV4ImageX signs an ImageX request (service=imagex, region=cn-north-1).
func sigV4ImageX(req *http.Request, accessKey, secretKey, sessionToken string, payload []byte) {
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	date := now.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Security-Token", sessionToken)
	payloadHash := sha256.Sum256(payload)
	canonical := strings.Join([]string{
		req.Method,
		"/",
		req.URL.RawQuery,
		"host:" + req.Host + "\n" + "x-amz-date:" + amzDate + "\n" + "x-amz-security-token:" + sessionToken + "\n",
		"host;x-amz-date;x-amz-security-token",
		hex.EncodeToString(payloadHash[:]),
	}, "\n")
	scope := date + "/cn-north-1/imagex/aws4_request"
	canonicalHash := sha256.Sum256([]byte(canonical))
	toSign := strings.Join([]string{
		"AWS4-HMAC-SHA256", amzDate, scope, hex.EncodeToString(canonicalHash[:]),
	}, "\n")
	sign := func(key []byte, data string) []byte {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(data))
		return mac.Sum(nil)
	}
	key := sign([]byte("AWS4"+secretKey), date)
	key = sign(key, "cn-north-1")
	key = sign(key, "imagex")
	key = sign(key, "aws4_request")
	signature := hex.EncodeToString(sign(key, toSign))
	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=host;x-amz-date;x-amz-security-token, Signature=%s",
		accessKey, scope, signature))
}

func (m *Manager) uploadDoubaoImage(ctx context.Context, snap *doubaoSnapshot, source string) (map[string]any, error) {
	image, err := loadDoubaoImage(ctx, source)
	if err != nil {
		return nil, err
	}
	// 1. prepare_upload
	prepared, err := m.doubaoJSON(ctx, snap, http.MethodPost, "/alice/resource/prepare_upload",
		map[string]any{"tenant_id": "5", "scene_id": "5", "resource_type": 2}, nil)
	if err != nil {
		return nil, err
	}
	uploadHost := doubaoAnyString(prepared, "upload_host")
	serviceID := doubaoAnyString(prepared, "service_id")
	auth, _ := prepared["upload_auth_token"].(map[string]any)
	accessKey := doubaoAnyString(auth, "access_key")
	secretKey := doubaoAnyString(auth, "secret_key")
	sessionToken := doubaoAnyString(auth, "session_token")
	if uploadHost == "" || serviceID == "" || accessKey == "" || secretKey == "" || sessionToken == "" {
		return nil, &doubaoError{status: 502, code: "image_upload_failed", message: "豆包图片上传凭证不完整"}
	}
	if m.doubaoBaseOverride == "" && !doubaoUploadHostAllowed(uploadHost) {
		return nil, &doubaoError{status: 502, code: "image_upload_failed", message: "豆包返回了不受信任的图片上传主机"}
	}
	scheme := "https"
	if m.doubaoBaseOverride != "" {
		scheme = "http"
	}
	client := m.doubaoHTTPClient(false)
	imagex := func(method string, query url.Values, payload []byte) (map[string]any, error) {
		u := &url.URL{Scheme: scheme, Host: uploadHost, Path: "/", RawQuery: query.Encode()}
		var body io.Reader
		if payload != nil {
			body = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
		if err != nil {
			return nil, err
		}
		req.Host = uploadHost
		sigV4ImageX(req, accessKey, secretKey, sessionToken, payload)
		resp, err := client.Do(req)
		if err != nil {
			return nil, &doubaoError{status: 502, code: "image_upload_failed", message: "豆包图片上传请求失败"}
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, doubaoMaxJSONBytes+1))
		if err != nil || len(raw) > doubaoMaxJSONBytes {
			return nil, &doubaoError{status: 502, code: "image_upload_failed", message: "豆包图片上传响应异常"}
		}
		var out map[string]any
		if json.Unmarshal(raw, &out) != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, &doubaoError{status: 502, code: "image_upload_failed",
				message: fmt.Sprintf("豆包图片上传失败（HTTP %d）", resp.StatusCode)}
		}
		return out, nil
	}

	// 2. ApplyImageUpload
	applyQuery := url.Values{
		"Action":        {"ApplyImageUpload"},
		"Version":       {"2018-08-01"},
		"ServiceId":     {serviceID},
		"FileSize":      {fmt.Sprint(len(image.data))},
		"FileExtension": {"." + image.format},
		"NeedFallback":  {"true"},
	}
	applied, err := imagex(http.MethodGet, applyQuery, nil)
	if err != nil {
		return nil, err
	}
	result, _ := applied["Result"].(map[string]any)
	address, _ := result["UploadAddress"].(map[string]any)
	sessionKey := doubaoAnyString(address, "SessionKey")
	hosts, _ := address["UploadHosts"].([]any)
	storeInfos, _ := address["StoreInfos"].([]any)
	if sessionKey == "" || len(hosts) == 0 || len(storeInfos) == 0 {
		return nil, &doubaoError{status: 502, code: "image_upload_failed", message: "豆包图片上传地址不完整"}
	}
	storageHost, _ := hosts[0].(string)
	storeInfo, _ := storeInfos[0].(map[string]any)
	storeURI := doubaoAnyString(storeInfo, "StoreUri")
	storeAuth := doubaoAnyString(storeInfo, "Auth")
	if storageHost == "" || storeURI == "" || storeAuth == "" {
		return nil, &doubaoError{status: 502, code: "image_upload_failed", message: "豆包图片存储信息不完整"}
	}
	if m.doubaoBaseOverride == "" && !doubaoStorageHostAllowed(storageHost) {
		return nil, &doubaoError{status: 502, code: "image_upload_failed", message: "豆包返回了不受信任的图片存储主机"}
	}

	// 3. binary upload
	uploadURL := &url.URL{Scheme: scheme, Host: storageHost, Path: "/upload/v1/" + storeURI}
	uploadReq, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL.String(), bytes.NewReader(image.data))
	if err != nil {
		return nil, err
	}
	uploadReq.Header.Set("Authorization", storeAuth)
	uploadReq.Header.Set("Content-CRC32", fmt.Sprintf("%08x", crc32.ChecksumIEEE(image.data)))
	uploadReq.Header.Set("Content-Type", "application/octet-stream")
	if snap.uid != "" {
		uploadReq.Header.Set("X-Storage-U", snap.uid)
	}
	uploadResp, err := client.Do(uploadReq)
	if err != nil {
		return nil, &doubaoError{status: 502, code: "image_upload_failed", message: "豆包图片二进制上传失败"}
	}
	io.Copy(io.Discard, io.LimitReader(uploadResp.Body, 64*1024))
	uploadResp.Body.Close()
	if uploadResp.StatusCode < 200 || uploadResp.StatusCode >= 300 {
		return nil, &doubaoError{status: 502, code: "image_upload_failed",
			message: fmt.Sprintf("豆包图片二进制上传失败（HTTP %d）", uploadResp.StatusCode)}
	}

	// 4. CommitImageUpload
	commitBody, _ := json.Marshal(map[string]any{
		"SessionKey":  sessionKey,
		"SuccessOids": []string{storeURI},
	})
	commitQuery := url.Values{
		"Action":    {"CommitImageUpload"},
		"Version":   {"2018-08-01"},
		"ServiceId": {serviceID},
	}
	committed, err := imagex(http.MethodPost, commitQuery, commitBody)
	if err != nil {
		return nil, err
	}
	width, height := doubaoCommittedSize(committed)

	// 5. register against the account
	digest := md5.Sum(image.data)
	identifier := uuid.NewString()
	name := "image." + image.format
	_, err = m.doubaoJSON(ctx, snap, http.MethodPost, "/alice/resource/register", map[string]any{
		"tenant_id": "5",
		"scene_id":  "5",
		"resource_list": []map[string]any{{
			"uri":           storeURI,
			"resource_type": 2,
			"meta": map[string]any{
				"image_meta": map[string]any{
					"data": map[string]any{
						"md5":        hex.EncodeToString(digest[:]),
						"identifier": identifier,
					},
					"parse_extra": map[string]any{},
					"image_info": map[string]any{
						"file_name": name,
						"format":    image.format,
						"size":      len(image.data),
					},
				},
			},
		}},
	}, nil)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"type":       1,
		"identifier": identifier,
		"image": map[string]any{
			"name": name,
			"uri":  storeURI,
			"image_ori": map[string]any{
				"url": "", "width": width, "height": height,
				"format": image.format, "url_formats": map[string]any{},
			},
		},
		"parse_state":   1,
		"review_state":  1,
		"upload_status": 1,
		"progress":      100,
		"src":           "",
	}, nil
}

func doubaoCommittedSize(committed map[string]any) (int, int) {
	result, _ := committed["Result"].(map[string]any)
	results, _ := result["Results"].([]any)
	if len(results) == 0 {
		return 0, 0
	}
	first, _ := results[0].(map[string]any)
	plugins, _ := first["PluginResult"].([]any)
	if len(plugins) == 0 {
		return 0, 0
	}
	plugin, _ := plugins[0].(map[string]any)
	width, _ := doubaoNum(plugin["ImageWidth"])
	height, _ := doubaoNum(plugin["ImageHeight"])
	return int(width), int(height)
}
