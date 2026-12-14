package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"Grail/internal/client"
	"Grail/internal/signing"
	"golang.org/x/term"
)

// 凭据类别：client.Client.Credential 与本地凭据库共用这套标识。
const (
	credPublish = "grail-publish"
	credRead    = "grail-read"
	credDeploy  = "cupbearer-deploy"
	credRootKey = "grail-root-key"
)

type credentialSpec struct {
	env    string // 环境变量名（显式 env 始终优先于本地凭据库）
	label  string // 交互提示文案
	secret bool   // true 时终端不回显
}

var credentialSpecs = map[string]credentialSpec{
	credPublish: {"GRAIL_PUBLISH_TOKEN", "Grail publish token", true},
	credRead:    {"GRAIL_READ_TOKEN", "Grail read token (空回车复用 publish token)", true},
	credDeploy:  {"CUPBEARER_DEPLOY_TOKEN", "Cupbearer deploy token", true},
	credRootKey: {"GRAIL_ROOT_PUBLIC_KEY", "Grail root public key (base64, 公开值)", false},
}

// credentialOrder 是 grail login 逐项索取凭据的固定顺序。
var credentialOrder = []string{credPublish, credRead, credDeploy, credRootKey}

// storedCredentials 是 grail 客户端侧的本地凭据库（<UserConfigDir>/grail/credentials.json）。
// 设置一次即持久化（目录 0700 / 文件 0600）；被原站拒绝时 CLI 会重新索取并覆盖。
type storedCredentials struct {
	PublishToken  string `json:"grail_publish_token,omitempty"`
	ReadToken     string `json:"grail_read_token,omitempty"`
	DeployToken   string `json:"cupbearer_deploy_token,omitempty"`
	RootPublicKey string `json:"grail_root_public_key,omitempty"`
}

func credentialsPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate user config dir: %w", err)
	}
	return filepath.Join(dir, "grail", "credentials.json"), nil
}

// loadStoredCredentials 读取本地凭据库；文件不存在视作全空，损坏则显式报错。
func loadStoredCredentials() (storedCredentials, error) {
	var store storedCredentials
	path, err := credentialsPath()
	if err != nil {
		return store, err
	}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return store, nil
	}
	if err != nil {
		return store, fmt.Errorf("read %s: %w", path, err)
	}
	if err := json.Unmarshal(raw, &store); err != nil {
		return store, fmt.Errorf("parse %s (delete it and run `grail login`): %w", path, err)
	}
	return store, nil
}

// saveStoredCredentials 原子落盘：临时文件 0600 + rename，与 preferences.json 同型。
func saveStoredCredentials(store storedCredentials) error {
	path, err := credentialsPath()
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	raw, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(dir, "credentials-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}

func (c *storedCredentials) get(kind string) string {
	switch kind {
	case credPublish:
		return c.PublishToken
	case credRead:
		return c.ReadToken
	case credDeploy:
		return c.DeployToken
	case credRootKey:
		return c.RootPublicKey
	}
	return ""
}

func (c *storedCredentials) set(kind, value string) {
	switch kind {
	case credPublish:
		c.PublishToken = value
	case credRead:
		c.ReadToken = value
	case credDeploy:
		c.DeployToken = value
	case credRootKey:
		c.RootPublicKey = value
	}
}

// peekCredential 静默取值：显式 env 优先，其次本地凭据库；都不存在返回空，不报错。
func peekCredential(kind string) string {
	if v := os.Getenv(credentialSpecs[kind].env); v != "" {
		return v
	}
	store, err := loadStoredCredentials()
	if err != nil {
		return ""
	}
	return store.get(kind)
}

// inputInteractive 判断能否向用户索取输入（stdin 是终端）。
func inputInteractive() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// promptCredential 向终端索取一个值（secret 类不回显）；空输入返回空串。
func promptCredential(kind, reason string) (string, error) {
	spec := credentialSpecs[kind]
	if reason != "" {
		fmt.Fprintf(os.Stderr, "%s: %s\n", spec.env, reason)
	}
	if !inputInteractive() {
		return "", fmt.Errorf("set %s to continue (or run `grail login` to persist it once)", spec.env)
	}
	if !spec.secret {
		fmt.Fprintf(os.Stderr, "%s: ", spec.label)
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		fmt.Fprintln(os.Stderr)
		return strings.TrimSpace(line), err
	}
	fmt.Fprintf(os.Stderr, "%s (输入不回显): ", spec.label)
	raw, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

// persistCredential 写入本地凭据库（value 为空即清除该项）。
func persistCredential(kind, value string) error {
	store, err := loadStoredCredentials()
	if err != nil {
		return err
	}
	store.set(kind, value)
	return saveStoredCredentials(store)
}

// resolveCredential 按 env → 凭据库 → 交互输入并持久化 的顺序取凭据。
// 非交互且取不到时显式报错，指引 login。
func resolveCredential(kind, reason string) (string, error) {
	if v := peekCredential(kind); v != "" {
		return v, nil
	}
	value, err := promptCredential(kind, reason)
	if err != nil {
		return "", err
	}
	if value == "" {
		return "", fmt.Errorf("set %s to continue (nothing entered)", credentialSpecs[kind].env)
	}
	if err := persistCredential(kind, value); err != nil {
		return "", err
	}
	return value, nil
}

// refreshCredential 在凭据被原站拒绝后重新索取：提示、落盘，并同步进程 env
// （env 优先级最高，保证同一次运行内的重试拿到的就是新值）。
func refreshCredential(kind, reason string) (string, error) {
	value, err := promptCredential(kind, reason)
	if err != nil {
		return "", err
	}
	if value == "" {
		return "", fmt.Errorf("no replacement entered for %s", credentialSpecs[kind].env)
	}
	if err := persistCredential(kind, value); err != nil {
		return "", err
	}
	os.Setenv(credentialSpecs[kind].env, value)
	return value, nil
}

// grailTokens 取 grail 原站的 publish/read 令牌。read 缺省复用 publish（旧语义）；
// requirePublish 为 true 时 publish 必需（缺失则交互索取，非交互报错）。
func grailTokens(requirePublish bool) (string, string, error) {
	publish := peekCredential(credPublish)
	read := peekCredential(credRead)
	var err error
	if publish == "" && requirePublish {
		publish, err = resolveCredential(credPublish, "")
		if err != nil {
			return "", "", err
		}
	}
	if read == "" {
		read = publish
	}
	if read == "" {
		read, err = resolveCredential(credRead, "")
		if err != nil {
			return "", "", err
		}
	}
	return publish, read, nil
}

// runLogin 实现 `grail login`：一次性录入四类凭据，可选对原站校验，写入本地凭据库。
func runLogin(ctx context.Context, args []string, transport http.RoundTripper, out io.Writer) error {
	flags := flag.NewFlagSet("grail login", flag.ContinueOnError)
	grailURL := flags.String("grail-url", os.Getenv("GRAIL_BASE_URL"), "grail 原站地址；给出则校验令牌，缺省跳过")
	cupbearerURL := flags.String("cupbearer-url", os.Getenv("CUPBEARER_BASE_URL"), "cupbearer 地址；给出则校验 deploy token，缺省跳过")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if !inputInteractive() {
		return fmt.Errorf("grail login requires an interactive terminal")
	}
	store, err := loadStoredCredentials()
	if err != nil {
		return err
	}
	for _, kind := range credentialOrder {
		spec := credentialSpecs[kind]
		current := store.get(kind)
		hint := "未设置"
		if current != "" {
			hint = fmt.Sprintf("已存 %d 字符，回车保留", len(current))
		}
		value, err := promptCredential(kind, hint)
		if err != nil {
			return err
		}
		if value == "" {
			continue
		}
		if kind == credRootKey {
			if _, derr := signing.DecodePublicKey(value); derr != nil {
				return fmt.Errorf("%s: %w", spec.env, derr)
			}
		}
		store.set(kind, value)
	}
	if err := saveStoredCredentials(store); err != nil {
		return err
	}
	// 给出了地址就校验令牌：401/403 重新索取（最多两轮），网络类错误只提示不阻断。
	// publish token 没有无副作用的鉴权端点可探测（读端点会拒绝它），不做登录期校验；
	// 运行期被原站拒绝时由 CLI 现场重新索取。
	if *grailURL != "" && store.get(credRead) != "" {
		kind := credRead
		token := store.get(kind)
		for attempt := 0; attempt < 2; attempt++ {
			err := checkGrailToken(ctx, *grailURL, kind, token, transport)
			if err == nil {
				break
			}
			if _, rejected := client.AuthRejected(err); !rejected {
				fmt.Fprintf(os.Stderr, "warn: %s not verified against %s: %v\n", credentialSpecs[kind].env, *grailURL, err)
				break
			}
			value, perr := promptCredential(kind, "原站拒绝了该令牌，请重新输入")
			if perr != nil {
				return perr
			}
			if value == "" {
				return fmt.Errorf("%s rejected and nothing entered", credentialSpecs[kind].env)
			}
			store.set(kind, value)
			token = value
		}
	}
	if *cupbearerURL != "" && store.get(credDeploy) != "" {
		token := store.get(credDeploy)
		for attempt := 0; attempt < 2; attempt++ {
			err := checkDeployToken(ctx, *cupbearerURL, token, transport)
			if err == nil {
				break
			}
			if _, rejected := client.AuthRejected(err); !rejected {
				fmt.Fprintf(os.Stderr, "warn: %s not verified against %s: %v\n", credentialSpecs[credDeploy].env, *cupbearerURL, err)
				break
			}
			value, perr := promptCredential(credDeploy, "cupbearer 拒绝了该令牌，请重新输入")
			if perr != nil {
				return perr
			}
			if value == "" {
				return fmt.Errorf("%s rejected and nothing entered", credentialSpecs[credDeploy].env)
			}
			store.set(credDeploy, value)
			token = value
		}
	}
	if err := saveStoredCredentials(store); err != nil {
		return err
	}
	path, _ := credentialsPath()
	fmt.Fprintf(out, "credentials saved to %s\n", path)
	return nil
}

// checkGrailToken 用给定令牌探测 grail 原站（GET /v1/deliveries 要求读凭据）。
func checkGrailToken(ctx context.Context, baseURL, kind, token string, transport http.RoundTripper) error {
	cl := client.New(baseURL).WithBearer(token)
	cl.HTTP.Transport = transport
	cl.Credential = kind
	_, err := cl.ListDeliveries(ctx, "", 1)
	return err
}

// checkDeployToken 用 deploy token 探测 cupbearer 编排面（GET /api/v1/deploy/deliveries）。
func checkDeployToken(ctx context.Context, baseURL, token string, transport http.RoundTripper) error {
	return newDeployClient(baseURL, token, transport).ping(ctx)
}
