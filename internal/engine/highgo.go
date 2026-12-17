package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/wublabdubdub/cndbgo/internal/bootstrap"
)

type InvalidLicense struct{}

func (*InvalidLicense) Error() string { return "License check failed (licchk)" }

var invalidHighGo = regexp.MustCompile(`(?i)License status\s*[:：]\s*(expired|invalid|abnormal)|(?:授权|许可)状态[：:]\s*(无效|异常|过期|已过期)`)

func (r *Runtime) highgoInitialize(ctx context.Context, ssl *bootstrap.OpenSSL, options bootstrap.CommandOptions, passwordFile string) (Initialized, error) {
	result := Initialized{Edition: r.Tuning.Edition}
	init := filepath.Join(r.Bin, "initdb")
	if r.Tuning.Mode != "pg" {
		return result, fmt.Errorf("瀚高仅支持 pg 兼容模式")
	}
	if err := ssl.HealBundledOpenSSLConflict(ctx, r.App, init, VendorEnvironment(r.Bin)["LD_LIBRARY_PATH"], options); err != nil {
		return result, err
	}
	args := []string{"-D", r.Data, "-E", "UTF8"}
	if r.Format == "bin" {
		license := filepath.Join(r.App, "license", "license.dat")
		if !nonempty(license) {
			return result, fmt.Errorf("瀚高 V9.0.10 企业版初始化需要官方 license.dat")
		}
		if checker := filepath.Join(r.Bin, "licchk"); executable(checker) {
			output, err := r.capture(ctx, checker, "-f", license)
			if r.Log != nil {
				_, _ = r.Log.Write(output)
			}
			if err != nil || invalidHighGo.Match(output) {
				return result, &InvalidLicense{}
			}
		}
		_, err := r.run(ctx, init, []string{"-D", r.Data, "-U", "highgo", "-E", "UTF8", "-A", "scram-sha-256", "--pwfile=" + passwordFile}, options)
		result.Edition = "enterprise"
		return result, err
	}
	help, err := r.capture(ctx, init, "--help")
	if err != nil {
		return result, fmt.Errorf("无法读取瀚高 initdb 选项：%w", err)
	}
	if result.Edition == "see" || !strings.Contains(string(help), "--username") {
		result.Edition = "see"
		file := filepath.Join(r.Work, "highgo.pwfile")
		if err := r.write(file, []byte(strings.Repeat(r.Password+"\n", 3)), 0o600); err != nil {
			return result, err
		}
		defer os.Remove(file)
		if _, err := r.run(ctx, init, append(args, "-A", "sm3", "--pwfile="+file), options); err != nil {
			return result, err
		}
		if helper := filepath.Join(r.Bin, "hg_sslkeygen.sh"); executable(helper) {
			options.Dir = r.Bin
			if _, err := r.run(ctx, helper, []string{r.Data}, options); err != nil && r.Log != nil {
				fmt.Fprintln(r.Log, "[cndbgo] 瀚高厂商脚本未生成 SSL 证书，启动前将检查证书和私钥。")
			}
		}
		return result, nil
	}
	result.Edition = "enterprise"
	if strings.Contains(string(help), "--hg_enable_secure_off") {
		args = append(args, "-B")
	}
	_, err = r.run(ctx, init, append(args, "-U", "highgo", "-A", "scram-sha-256", "--pwfile="+passwordFile), options)
	return result, err
}

func (r *Runtime) PrepareSSL(ctx context.Context, lookup func(string) string) error {
	cert, key, ca := filepath.Join(r.Data, "server.crt"), filepath.Join(r.Data, "server.key"), filepath.Join(r.Data, "root.crt")
	for _, path := range []string{cert, key, ca} {
		if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
			return fmt.Errorf("瀚高证书或私钥路径不是普通文件 %s", path)
		} else if err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	generate := !nonempty(cert) || !nonempty(key)
	if !generate {
		if _, err := os.Lstat(ca); err == nil {
			return nil
		}
	}
	openssl := lookup("openssl")
	if generate && openssl == "" {
		config := filepath.Join(r.Data, "postgresql.conf")
		content, err := readVendorFile(config, 0)
		if err != nil {
			return err
		}
		configText := strings.TrimRight(string(content), "\r\n")
		lastLine := configText[strings.LastIndexByte(configText, '\n')+1:]
		if lastLine == "ssl = off" {
			return nil
		}
		if r.Log != nil {
			fmt.Fprintln(r.Log, "[cndbgo] 未找到 OpenSSL 命令，瀚高 SSL 已关闭。")
		}
		return r.write(config, append(content, []byte("\nssl = off\n")...), 0o600)
	}
	if generate {
		stage, err := os.MkdirTemp(r.Data, ".cndbgo-ssl.")
		if err != nil {
			return err
		}
		defer os.RemoveAll(stage)
		if r.Owner != nil {
			if err := os.Chown(stage, r.Owner.UID, r.Owner.GID); err != nil {
				return err
			}
		}
		stageCert, stageKey := filepath.Join(stage, "server.crt"), filepath.Join(stage, "server.key")
		options := r.options()
		options.Dir = r.Data
		options.Env = []string{"PATH=" + bootstrap.SystemPath, "LANG=C.UTF-8", "TMPDIR=" + stage}
		if _, err := r.run(ctx, openssl, []string{"req", "-new", "-x509", "-newkey", "rsa:2048", "-days", "3650", "-nodes",
			"-out", stageCert, "-keyout", stageKey, "-subj", "/CN=cndbgo-highgo"}, options); err != nil {
			return err
		}
		if err := os.Chmod(stageCert, 0o644); err != nil {
			return err
		}
		if err := os.Chmod(stageKey, 0o600); err != nil {
			return err
		}
		first, second := cert, key
		if nonempty(key) {
			first, second = key, cert
		}
		for _, dest := range []string{first, second} {
			if err := os.Rename(filepath.Join(stage, filepath.Base(dest)), dest); err != nil {
				return err
			}
		}
	}
	if _, err := os.Lstat(ca); os.IsNotExist(err) {
		data, err := readVendorFile(cert, 1024*1024)
		if err != nil {
			return err
		}
		return r.write(ca, data, 0o644)
	}
	return nil
}
