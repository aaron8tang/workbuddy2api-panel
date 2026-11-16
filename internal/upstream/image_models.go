// image_models.go 图像生成模型目录探测。
//
// 为什么单独探测：/v1/models 的对话目录由 nonChatModel 按 tags 剔除生成类模型
//（text-to-image / image-to-image 等，见 client.go:1403），因为它们走 /v2/images/*
// 专用端点、作为对话模型选上去只会报 11102。但既然网关已实现图像端点，这些模型
// 必须能被客户端发现——本文件用同一批 /v3/config 探测结果，反向只取生成类条目。
//
// UA 敏感性（实测 2026-11-01，CN 账号，同一目录不同 UA 下发不同生成模型集合）：
//   - IDE UA（CodeBuddyIDE/4.12.0）  → hunyuan-image-alpha
//   - CLI UA（CLI/2.63.2）           → hunyuan-image-alpha / hunyuan-image-alpha-edit
//   - 桌面端 UA（WorkBuddy/5.9.3）   → hunyuan-image-v3.0-art
//
// 三路取并集（与 global 探测同一「UA 各有所长」结论），去重 key = 模型 id。
package upstream

import (
	"errors"
	"log"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

// errNoImageModels 三路探活都成功但没有图像模型时的返回值（区别于探活失败）。
var errNoImageModels = errors.New("no image generation models in catalog")

// imageTags 图像生成类标签集合（tags 命中任一即视为图像模型）。
var imageTags = map[string]bool{
	"text-to-image": true,
	"image-to-image": true,
}

// isImageTagged 判断目录条目的 tags 是否含图像生成标签。
func isImageTagged(tags []string) bool {
	for _, t := range tags {
		if imageTags[t] {
			return true
		}
	}
	return false
}

// ImageModels 探测图像生成模型目录（三路 UA 并集，去重 key = id）。
// 任一探路失败只 warn 不拖累其余（与 FetchModels 的多路容错同口径）；
// 全部失败返回空列表 + 错误（调用方据此走负缓存，不编造名单）。
func (c *Client) ImageModels(a *auth.Auth) ([]ModelInfo, error) {
	uas := []string{codeBuddyIDEUA, codeBuddyCLIUA, c.defaultWorkBuddyUAFor(a)}
	seen := make(map[string]bool, 8)
	out := make([]ModelInfo, 0, 8)
	var lastErr error
	ok := 0
	for _, ua := range uas {
		byID, _, err := c.fetchV3ConfigModelMap(a, ua)
		if err != nil {
			lastErr = err
			log.Printf("WARN: [upstream] image models: v3/config probe failed (ua=%q): %v", ua, err)
			continue
		}
		ok++
		for id, mi := range byID {
			if seen[id] || !isImageTagged(mi.Tags) {
				continue
			}
			seen[id] = true
			out = append(out, mi)
		}
	}
	if ok == 0 {
		if lastErr == nil {
			lastErr = errNoImageModels
		}
		return nil, lastErr
	}
	return out, nil
}
