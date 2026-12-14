package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ciAllMaxDepth 是 `grail ci all` 向下发现 delivery.yaml 的最大目录层级
// （相对起始目录的路径段数），与 ci-all.sh 的 find -maxdepth 3 对齐。
const ciAllMaxDepth = 3

// deliveryConfigName 是被视为交付清单的文件名。
const deliveryConfigName = "delivery.yaml"

// discoverDeliveryConfigs 从 root 向下扫描各级子目录里的 delivery.yaml：
// 跳过隐藏目录（.git 等），深度受限，结果按路径排序保证稳定顺序。
func discoverDeliveryConfigs(root string, maxDepth int) ([]string, error) {
	var found []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			// 单个子目录不可读不阻断整体发现。
			if path != root && entry != nil && entry.IsDir() {
				return filepath.SkipDir
			}
			if path == root {
				return err
			}
			return nil
		}
		if entry.IsDir() {
			if path == root {
				return nil
			}
			if strings.HasPrefix(entry.Name(), ".") {
				return filepath.SkipDir
			}
			rel, relErr := filepath.Rel(root, path)
			if relErr == nil && strings.Count(rel, string(filepath.Separator))+1 >= maxDepth {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Name() != deliveryConfigName {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil || strings.Count(rel, string(filepath.Separator)) > maxDepth {
			return nil
		}
		found = append(found, path)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(found)
	return found, nil
}

// hasDesired 判断选中项目里是否有任何一个声明了期望状态（可作为交付服务）。
func hasDesired(cfg *deliveryConfig, names []string) bool {
	for _, name := range names {
		if p := cfg.Projects[name]; p != nil && p.Desired != nil {
			return true
		}
	}
	return false
}

// runCIAll 实现 `grail ci all`：从当前目录发现全部交付清单，逐仓执行完整协议
// （差异检查 → 构建发布 → 提交交付 → 自动批准/应用 → 等终态），单仓失败不阻断
// 其余仓库，最后输出汇总并以非零码收尾。
func runCIAll(ctx context.Context, opts *ciOptions, transport http.RoundTripper, out io.Writer) error {
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	configs, err := discoverDeliveryConfigs(root, ciAllMaxDepth)
	if err != nil {
		return fmt.Errorf("discover %s under %s: %w", deliveryConfigName, root, err)
	}
	if len(configs) == 0 {
		return fmt.Errorf("no %s found within %d levels under %s", deliveryConfigName, ciAllMaxDepth, root)
	}
	progressf(out, "discovered %d %s file(s) under %s\n", len(configs), deliveryConfigName, root)
	type repoResult struct {
		Repo   string
		Status string
	}
	results := make([]repoResult, 0, len(configs))
	failures := 0
	for i, cfgPath := range configs {
		repo := filepath.Dir(cfgPath)
		label, relErr := filepath.Rel(root, repo)
		if relErr != nil {
			label = repo
		}
		progressf(out, "\n===== [%d/%d] %s =====\n", i+1, len(configs), label)
		sub := *opts
		// All 保持为 true：executeCI 依赖它识别全量模式（纯产物仓自动降级）；
		// 单仓入口在 runCI 处分流，runCIWithAuthRetry 不会再触发展开逻辑。
		sub.Config = cfgPath
		if err := runCIWithAuthRetry(ctx, &sub, transport, out); err != nil {
			failures++
			results = append(results, repoResult{Repo: label, Status: "failed: " + firstLine(err.Error())})
			progressf(out, "[%s] FAILED: %v\n", label, err)
			continue
		}
		results = append(results, repoResult{Repo: label, Status: "ok"})
	}
	progressf(out, "\n===== ci-all summary =====\n")
	for _, r := range results {
		progressf(out, "%-32s %s\n", r.Repo, r.Status)
	}
	if failures > 0 {
		return fmt.Errorf("%d/%d repo(s) failed", failures, len(configs))
	}
	return nil
}
