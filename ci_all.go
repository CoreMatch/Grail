package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// ciAllMaxDepth 是 `grail ci all` 向下发现 delivery.yaml 的最大目录层级
// （相对起始目录的路径段数），与 ci-all.sh 的 find -maxdepth 3 对齐。
const ciAllMaxDepth = 3

// deliveryConfigName 是被视为交付清单的文件名。
const deliveryConfigName = "delivery.yaml"

// 汇总表里的单仓结果。
const (
	statusOK      = "ok"
	statusNotRun  = "not run"
	statusFailed  = "failed"
	failedPreview = statusFailed + ": "
)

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

// hasDesired 判断选中项目里是否有任何一个可参与交付：服务声明了期望状态，
// 静态站点声明了 site 块（站点没有 desired，环境绑定来自环境清单）。
func hasDesired(cfg *deliveryConfig, names []string) bool {
	for _, name := range names {
		if p := cfg.Projects[name]; p != nil && (p.Desired != nil || p.Kind == "static_site") {
			return true
		}
	}
	return false
}

// afterLabel 把清单目录标签与 after 里写的目标归一成同一个可比形式：斜杠分隔、
// 去掉首尾空白与多余的 ./ 与尾斜杠，这样 `matchcore/arena`、`matchcore/arena/`
// 与 `./matchcore/arena` 指的是同一个仓。
func afterLabel(text string) string {
	return path.Clean(filepath.ToSlash(strings.TrimSpace(text)))
}

// readDeclaredAfter 轻量读取一份清单顶层声明的跨仓顺序（after），只为建图，
// 不做完整校验。清单读不出来或语法不可解析时按「没有声明」处理——该仓稍后会在
// 完整加载时报出真正的错误，不在这一步替它判死刑；但 after 写了却不是字符串
// 列表时显式报错，顺序被误读等于并行度出错，必须当场指出。
func readDeclaredAfter(configPath string) ([]string, error) {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return nil, nil
	}
	var probe struct {
		After any `yaml:"after"`
	}
	if yaml.Unmarshal(raw, &probe) != nil {
		return nil, nil
	}
	switch declared := probe.After.(type) {
	case nil:
		return nil, nil
	case []any:
		var after []string
		for _, item := range declared {
			text, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%s: after must be a list of repository labels", configPath)
			}
			if strings.TrimSpace(text) != "" {
				after = append(after, text)
			}
		}
		return after, nil
	default:
		return nil, fmt.Errorf("%s: after must be a list of repository labels", configPath)
	}
}

// buildRepoGraph 把每份清单声明的 after 解析成「仓标签 → 必须先完成的仓标签」。
// 目标先按标签全等匹配，匹配不上再按目录名匹配（须在本次发现的仓里全局唯一）；
// 自引用、认不出目标、目录名有歧义都算配置错误，连同出错仓一起报出。
// 返回的图覆盖每个标签（没有依赖时是空切片），依赖列表已去重并排序。
func buildRepoGraph(labels []string, declared map[string][]string) (map[string][]string, error) {
	byLabel := make(map[string]string, len(labels))
	byBase := make(map[string][]string, len(labels))
	for _, label := range labels {
		byLabel[afterLabel(label)] = label
		byBase[path.Base(afterLabel(label))] = append(byBase[path.Base(afterLabel(label))], label)
	}

	graph := make(map[string][]string, len(labels))
	for _, label := range labels {
		graph[label] = nil
	}
	var problems []string
	for _, label := range labels {
		picked := map[string]bool{}
		for _, want := range declared[label] {
			target := afterLabel(want)
			resolved := byLabel[target]
			if resolved == "" && len(byBase[target]) == 1 {
				// 只写了目录名，且本次发现里没有同名仓。
				resolved = byBase[target][0]
			}
			if resolved == "" {
				if len(byBase[target]) > 1 {
					problems = append(problems, fmt.Sprintf("%s: after %q matches %d repos (%s), use the path from the scan root",
						label, want, len(byBase[target]), strings.Join(byBase[target], ", ")))
				} else {
					problems = append(problems, fmt.Sprintf("%s: after %q is not a discovered %s directory", label, want, deliveryConfigName))
				}
				continue
			}
			if resolved == label {
				problems = append(problems, fmt.Sprintf("%s: after names itself", label))
				continue
			}
			picked[resolved] = true
		}
		for _, dep := range sortedKeys(picked) {
			graph[label] = append(graph[label], dep)
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, fmt.Errorf("invalid after: declarations: %s", strings.Join(problems, "; "))
	}
	return graph, nil
}

// validateDAG 检测跨仓顺序图里的环，并给出一个依赖在前的确定性拓扑序
// （同层按标签字典序，保证同一份配置每次排出同样的起跑顺序）。
func validateDAG(graph map[string][]string) ([]string, error) {
	const (
		untouched = 0
		visiting  = 1
		expanded  = 2
	)
	state := make(map[string]int, len(graph))
	var order []string
	var stack []string
	var visit func(label string) error
	visit = func(label string) error {
		switch state[label] {
		case expanded:
			return nil
		case visiting:
			// 环：把栈里从该标签首次出现处到此刻的路径原样报出来。
			start := 0
			for i, on := range stack {
				if on == label {
					start = i
					break
				}
			}
			cycle := append(append([]string{}, stack[start:]...), label)
			return fmt.Errorf("after: declares a cycle: %s", strings.Join(cycle, " -> "))
		}
		state[label] = visiting
		stack = append(stack, label)
		for _, dep := range graph[label] {
			if err := visit(dep); err != nil {
				return err
			}
		}
		stack = stack[:len(stack)-1]
		state[label] = expanded
		order = append(order, label)
		return nil
	}
	for _, label := range sortedKeys(graph) {
		if err := visit(label); err != nil {
			return nil, err
		}
	}
	return order, nil
}

// ciAllJobs 把 --jobs 换算成实际并发上限：>0 用该值，<0 不限并发（返回 0），
// 未指定（0）按本机 CPU 核数并行。
func ciAllJobs(jobs int) int {
	switch {
	case jobs < 0:
		return 0
	case jobs == 0:
		return runtime.NumCPU()
	default:
		return jobs
	}
}

// runCIAll 实现 `grail ci all`：从当前目录发现全部交付清单，默认并行执行各仓的
// 完整协议（差异检查 → 构建发布 → 提交交付 → 自动批准/应用 → 等终态），只有清单
// 用顶层 after 显式声明跨仓先后时才排队。after 指向不存在的仓或成环属于配置错误，
// 在起跑前整体报错。单仓失败不阻断其余仓库，每仓输出整块刷出避免交错，
// 最后按发现顺序输出汇总并以非零码收尾。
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
	labels := make([]string, len(configs))
	indexOf := make(map[string]int, len(configs))
	for i, cfgPath := range configs {
		label, relErr := filepath.Rel(root, filepath.Dir(cfgPath))
		if relErr != nil {
			label = filepath.Dir(cfgPath)
		}
		labels[i] = label
		indexOf[label] = i
	}
	declared := make(map[string][]string, len(configs))
	for i, cfgPath := range configs {
		after, aerr := readDeclaredAfter(cfgPath)
		if aerr != nil {
			return aerr
		}
		declared[labels[i]] = after
	}
	graph, err := buildRepoGraph(labels, declared)
	if err != nil {
		return err
	}
	order, err := validateDAG(graph)
	if err != nil {
		return err
	}

	limit := ciAllJobs(opts.Jobs)
	if limit > 0 {
		progressf(out, "discovered %d %s file(s) under %s, running up to %d repo(s) at a time\n",
			len(configs), deliveryConfigName, root, limit)
	} else {
		progressf(out, "discovered %d %s file(s) under %s, running all repos at once\n",
			len(configs), deliveryConfigName, root)
	}

	var sem chan struct{}
	if limit > 0 {
		sem = make(chan struct{}, limit)
	}
	statuses := make([]string, len(configs))
	done := make(map[string]chan struct{}, len(configs))
	for _, label := range labels {
		done[label] = make(chan struct{})
	}
	var (
		wg       sync.WaitGroup
		flushMu  sync.Mutex
		canceled bool
	)
	// 按拓扑序抢槽再起协程：并发受限（含 --jobs 1）时依赖一定先起跑，
	// 不会出现占着槽位互等的死锁。
	for j, label := range order {
		if sem != nil {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				// 取消：还没起跑的仓如实记为未跑，已起跑的照常收尾。
				for _, pending := range order[j:] {
					statuses[indexOf[pending]] = statusNotRun
				}
				canceled = true
			}
			if canceled {
				break
			}
		}
		wg.Add(1)
		go func(index int, label string) {
			defer wg.Done()
			if sem != nil {
				defer func() { <-sem }()
			}
			// 每仓写独立缓冲，跑完再整块刷出，并行时输出不交错。
			buf := new(bytes.Buffer)
			defer func() {
				close(done[label])
				flushMu.Lock()
				defer flushMu.Unlock()
				progressf(out, "\n===== [%d/%d] %s =====\n%s", index+1, len(configs), label, buf.String())
			}()
			for _, dep := range graph[label] {
				select {
				case <-done[dep]:
				case <-ctx.Done():
					statuses[index] = statusNotRun
					return
				}
			}
			sub := *opts
			// All 保持为 true：executeCI 依赖它识别全量模式（纯产物仓自动降级）；
			// 单仓入口在 runCI 处分流，runCIWithAuthRetry 不会再触发展开逻辑。
			sub.Config = configs[index]
			if err := runCIWithAuthRetry(ctx, &sub, transport, buf); err != nil {
				statuses[index] = failedPreview + firstLine(err.Error())
				fmt.Fprintf(buf, "[%s] FAILED: %v\n", label, err)
				return
			}
			statuses[index] = statusOK
		}(indexOf[label], label)
	}
	wg.Wait()

	failures, skipped := 0, 0
	progressf(out, "\n===== ci-all summary =====\n")
	for i, label := range labels {
		status := statuses[i]
		if status == "" {
			status = statusNotRun
		}
		switch {
		case strings.HasPrefix(status, failedPreview):
			failures++
		case status == statusNotRun:
			skipped++
		}
		progressf(out, "%-32s %s\n", label, status)
	}
	if failures > 0 {
		return fmt.Errorf("%d/%d repo(s) failed", failures, len(configs))
	}
	if skipped > 0 {
		return fmt.Errorf("%d/%d repo(s) did not run before the context was cancelled", skipped, len(configs))
	}
	return nil
}
