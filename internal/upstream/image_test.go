// image_test.go 图像生成端点测试：上游请求体分派、响应解析、错误分类、
// 入站 body 归一化、路径识别。
package upstream

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

// imageTestClient 构造指向 httptest 服务器的 Client（chatBase 覆写）。
func imageTestClient(t *testing.T, handler http.HandlerFunc) (*Client, *auth.Auth) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := New()
	c.ChatBaseCN = srv.URL
	c.HTTP = srv.Client()
	return c, &auth.Auth{UID: "u1", AccessToken: "tok"}
}

// TestImageBodyBranches 出站请求体按模型前缀分派（官方 buildBaseRequestBody 三态）。
func TestImageBodyBranches(t *testing.T) {
	cases := []struct {
		name      string
		model     string
		req       ImageRequest
		wantKeys  []string
		absentKey []string
	}{
		{
			name:      "hunyuan 只带 model/prompt/size/n（不接受 response_format）",
			model:     "hunyuan-image-v3.0",
			req:       ImageRequest{Prompt: "cat", Size: "1024x1024", N: 2, ResponseFormat: "b64_json", Quality: "high"},
			wantKeys:  []string{"model", "prompt", "size", "n"},
			absentKey: []string{"response_format", "quality"},
		},
		{
			name:      "gemini 只带 model/prompt/size",
			model:     "gemini-2.5-flash-image",
			req:       ImageRequest{Prompt: "cat", ResponseFormat: "b64_json", N: 3},
			wantKeys:  []string{"model", "prompt", "size"},
			absentKey: []string{"response_format", "n", "quality"},
		},
		{
			name:     "gpt-image 系可带 response_format 等",
			model:    "gpt-image-2.5-sunburst",
			req:      ImageRequest{Prompt: "cat", ResponseFormat: "b64_json", N: 1, Quality: "high", Style: "vivid", Background: "opaque"},
			wantKeys: []string{"model", "prompt", "size", "response_format", "n", "quality", "style", "background"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := imageBody(c.req, c.model)
			for _, k := range c.wantKeys {
				if _, ok := body[k]; !ok {
					t.Errorf("missing key %q in %v", k, body)
				}
			}
			for _, k := range c.absentKey {
				if _, ok := body[k]; ok {
					t.Errorf("key %q must be absent in %v", k, body)
				}
			}
			if body["size"] != "1024x1024" {
				t.Errorf("size = %v want 1024x1024", body["size"])
			}
		})
	}
}

// TestImageBodyDefaultSize 未指定 size 时补缺省 1024x1024。
func TestImageBodyDefaultSize(t *testing.T) {
	body := imageBody(ImageRequest{Prompt: "x"}, "gpt-image-2.5-sunburst")
	if body["size"] != defaultImageSize {
		t.Fatalf("size = %v want %s", body["size"], defaultImageSize)
	}
}

// TestGenerateImageSuccessURL 解析 url 形态响应（hunyuan 系）。
func TestGenerateImageSuccessURL(t *testing.T) {
	c, a := imageTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != ImageGenerationsPath {
			t.Errorf("path = %s want %s", r.URL.Path, ImageGenerationsPath)
		}
		// 请求头必须带 chat 那套（Authorization / X-CodeBuddy-Request / Origin）。
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("Authorization = %q", got)
		}
		if r.Header.Get("X-CodeBuddy-Request") != "1" {
			t.Error("X-CodeBuddy-Request missing")
		}
		if r.Header.Get("Accept") != "application/json" {
			t.Errorf("Accept = %q want application/json (图像不是 SSE)", r.Header.Get("Accept"))
		}
		raw, _ := io.ReadAll(r.Body)
		var sent map[string]any
		if err := json.Unmarshal(raw, &sent); err != nil {
			t.Errorf("outbound body not JSON: %v", err)
		}
		if sent["model"] != "hunyuan-image-v3.0" {
			t.Errorf("model = %v", sent["model"])
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"OK","requestId":"rid-1","data":{"created":1,` +
			`"data":[{"url":"https://cos/x.png","revised_prompt":"improved"}],"usage":{"credit":10.57}}}`))
	})
	res, err := c.GenerateImage(context.Background(), a,
		ImageRequest{Model: "hunyuan-image-v3.0", Prompt: "cat"}, "", ChatMeta{})
	if err != nil {
		t.Fatalf("GenerateImage: %v", err)
	}
	if len(res.Data) != 1 || res.Data[0]["url"] != "https://cos/x.png" {
		t.Fatalf("data = %v", res.Data)
	}
	if !res.HasCredit || res.Credit != 10.57 {
		t.Fatalf("credit = %v has=%v", res.Credit, res.HasCredit)
	}
	if res.RevisedPrompt != "improved" || res.RequestID != "rid-1" {
		t.Fatalf("revised=%q rid=%q", res.RevisedPrompt, res.RequestID)
	}
}

// TestGenerateImageSuccessB64 解析 b64_json 形态响应（gpt-image 系）。
func TestGenerateImageSuccessB64(t *testing.T) {
	c, a := imageTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"msg":"OK","data":{"data":[{"b64_json":"QUJD"}],"usage":{"credit":1.13}}}`))
	})
	res, err := c.GenerateImage(context.Background(), a,
		ImageRequest{Model: "gpt-image-2.5-sunburst", Prompt: "cat", ResponseFormat: "b64_json"}, "", ChatMeta{})
	if err != nil {
		t.Fatalf("GenerateImage: %v", err)
	}
	if len(res.Data) != 1 || res.Data[0]["b64_json"] != "QUJD" {
		t.Fatalf("data = %v", res.Data)
	}
}

// TestGenerateImageEditsUsesEditsPath 带 image 时改走 /v2/images/edits 并注入 image 数组。
func TestGenerateImageEditsUsesEditsPath(t *testing.T) {
	c, a := imageTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != ImageEditsPath {
			t.Errorf("path = %s want %s", r.URL.Path, ImageEditsPath)
		}
		raw, _ := io.ReadAll(r.Body)
		var sent map[string]any
		_ = json.Unmarshal(raw, &sent)
		imgs, _ := sent["image"].([]any)
		if len(imgs) != 1 || imgs[0] != "data:image/png;base64,QUJD" {
			t.Errorf("image = %v", sent["image"])
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"OK","data":{"data":[{"url":"https://cos/y.png"}]}}`))
	})
	res, err := c.GenerateImage(context.Background(), a,
		ImageRequest{Model: "hunyuan-image-alpha-edit", Prompt: "edit",
			Images: []string{"data:image/png;base64,QUJD"}}, "", ChatMeta{})
	if err != nil {
		t.Fatalf("GenerateImage: %v", err)
	}
	if len(res.Data) != 1 {
		t.Fatalf("data = %v", res.Data)
	}
}

// TestGenerateImageHTTPError 上游 400 带业务信封 → *Error 且经 Classify 分类。
func TestGenerateImageHTTPError(t *testing.T) {
	c, a := imageTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":14401,"msg":"Create image failed with error: Image model [x] route config not found","requestId":"rid"}`))
	})
	_, err := c.GenerateImage(context.Background(), a, ImageRequest{Model: "x", Prompt: "cat"}, "", ChatMeta{})
	var ue *Error
	if !asError(err, &ue) {
		t.Fatalf("want *Error, got %T: %v", err, err)
	}
	if ue.Status != http.StatusBadRequest {
		t.Errorf("status = %d want 400", ue.Status)
	}
	if ue.Kind == ErrNone {
		t.Errorf("kind must not be ErrNone for 400")
	}
}

// TestGenerateImageEmptyData 上游 200 但无图 → 报错（不返回空响应骗客户端）。
func TestGenerateImageEmptyData(t *testing.T) {
	c, a := imageTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"msg":"OK","data":{"data":[]}}`))
	})
	_, err := c.GenerateImage(context.Background(), a, ImageRequest{Model: "x", Prompt: "cat"}, "", ChatMeta{})
	if err == nil || !strings.Contains(err.Error(), "no image data") {
		t.Fatalf("err = %v want no image data", err)
	}
}

// TestGenerateImageBusinessCodeNonZero 200 + code!=0 → 按业务错误返回。
func TestGenerateImageBusinessCodeNonZero(t *testing.T) {
	c, a := imageTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":14018,"msg":"credits exhausted","data":null}`))
	})
	_, err := c.GenerateImage(context.Background(), a, ImageRequest{Model: "x", Prompt: "cat"}, "", ChatMeta{})
	var ue *Error
	if !asError(err, &ue) {
		t.Fatalf("want *Error, got %T", err)
	}
	if ue.Kind != ErrHardCredit {
		t.Errorf("kind = %v want ErrHardCredit (14018 credits exhausted)", ue.Kind)
	}
}

// TestIsImageModel 模型名识别（handler 侧参数校验与提示用）。
func TestIsImageModel(t *testing.T) {
	cases := map[string]bool{
		"hunyuan-image-v3.0":          true,
		"hunyuan-image-alpha-edit":    true,
		"gpt-image-2.5-sunburst":      true,
		"gemini-2.5-flash-image":      true,
		"glm-5.3":                     false,
		"deepseek-v4.1-flash":         false,
		"kling-video-v3":              false,
		"":                            false,
		"imagen-3.0":                  false,
	}
	for model, want := range cases {
		if got := IsImageModel(model); got != want {
			t.Errorf("IsImageModel(%q) = %v want %v", model, got, want)
		}
	}
}

// asError errors.As 的最小封装（避免测试文件再导 errors 与 *Error 同名冲突）。
func asError(err error, target **Error) bool {
	if err == nil {
		return false
	}
	if e, ok := err.(*Error); ok {
		*target = e
		return true
	}
	return false
}
