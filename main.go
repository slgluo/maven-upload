package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

var (
	flagNexusURL string
	flagUser     string
	flagPass     string
	flagRepo     string
	flagLocalDir string
)

// 自定义日志处理器，只隐藏 level 和 msg 的键名
type SimpleHandler struct {
	out io.Writer
}

func (h *SimpleHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= slog.LevelInfo
}

func (h *SimpleHandler) Handle(ctx context.Context, r slog.Record) error {
	var parts []string

	// 添加消息（不显示 msg= 键名）
	parts = append(parts, r.Message)

	// 添加属性（显示键名=值的格式）
	r.Attrs(func(a slog.Attr) bool {
		parts = append(parts, fmt.Sprintf("%s=%v", a.Key, a.Value))
		return true
	})

	// 输出到标准输出
	fmt.Fprintln(h.out, strings.Join(parts, " "))
	return nil
}

func (h *SimpleHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return h
}

func (h *SimpleHandler) WithGroup(name string) slog.Handler {
	return h
}

func main() {
	// 使用自定义的简单处理器
	handler := &SimpleHandler{out: os.Stdout}
	logger := slog.New(handler)
	slog.SetDefault(logger)

	root := &cobra.Command{
		Use:   "maven-upload",
		Short: "Upload local Maven repository jars to a Nexus3 Maven repo",
		RunE: func(cmd *cobra.Command, args []string) error {
			return run(cmd.Context())
		},
	}

	cwd, _ := os.Getwd()

	root.Flags().StringVar(&flagNexusURL, "nexus", "", "Nexus base URL")
	root.Flags().StringVarP(&flagUser, "username", "u", "", "Nexus username")
	root.Flags().StringVarP(&flagPass, "password", "p", "", "Nexus password (or use NEXUS_PASSWORD env)")
	root.Flags().StringVarP(&flagRepo, "repo", "r", "", "Target Nexus repository name")
	root.Flags().StringVarP(&flagLocalDir, "local", "d", cwd, "Local Maven repository directory (defaults to current directory)")

	_ = root.MarkFlagRequired("url")
	_ = root.MarkFlagRequired("username")
	// password may also come from env, so not required
	_ = root.MarkFlagRequired("repo")

	if err := root.Execute(); err != nil {
		slog.Error("Error: ", err)
	}
}

type artifact struct {
	GroupID    string
	ArtifactID string
	Version    string
	// For multi-asset uploads, we keep a list of assets discovered under the same GAV.
	Assets []Asset
}

type Asset struct {
	Path       string
	Extension  string
	Classifier string // optional, empty when none
}

func run(ctx context.Context) error {
	if flagPass == "" {
		flagPass = os.Getenv("NEXUS_PASSWORD")
	}
	if flagPass == "" {
		return errors.New("password not provided: use --password or NEXUS_PASSWORD env var")
	}

	base, err := url.Parse(flagNexusURL)
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}
	if base.Scheme == "" || base.Host == "" {
		return fmt.Errorf("invalid url: %s", flagNexusURL)
	}

	slog.Info("Starting upload to Nexus3",
		"url", base.String(),
		"repo", flagRepo,
		"local_dir", flagLocalDir,
	)

	arts, err := discoverArtifacts(flagLocalDir)
	if err != nil {
		return err
	}
	if len(arts) == 0 {
		slog.Warn("No artifacts (.jar) found to upload. Ensure local-dir points to a Maven repository structure.")
		return nil
	}

	endpoint := base.JoinPath("/service/rest/v1/components").String()
	q := url.Values{"repository": []string{flagRepo}}
	endpoint = endpoint + "?" + q.Encode()

	client := &http.Client{Timeout: 60 * time.Second}

	success := 0
	failed := 0
	for i, a := range arts {
		slog.Info("Uploading",
			"groupId", a.GroupID,
			"artifactId", a.ArtifactID,
			"version", a.Version,
			"assets", len(a.Assets),
			"progress", fmt.Sprintf("(%d/%d)", i+1, len(arts)),
		)

		if err := uploadArtifact(ctx, client, endpoint, a, flagUser, flagPass); err != nil {
			failed++
			slog.Error("Upload failed",
				"error", err,
				"gav", fmt.Sprintf("%s:%s:%s", a.GroupID, a.ArtifactID, a.Version),
			)
		} else {
			success++
		}
	}

	slog.Info("Upload finished",
		"uploaded", success,
		"failed", failed,
		"total", len(arts),
	)

	if failed > 0 {
		return fmt.Errorf("%d uploads failed", failed)
	}
	return nil
}

func discoverArtifacts(root string) ([]artifact, error) {
	// Map key: groupId|artifactId|version
	type key struct {
		g, a, v string
	}
	acc := map[key]*artifact{}

	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		lower := strings.ToLower(name)

		// Only consider common Maven extensions
		var ext string
		switch {
		case strings.HasSuffix(lower, ".jar"):
			ext = "jar"
		case strings.HasSuffix(lower, ".pom"):
			ext = "pom"
		case strings.HasSuffix(lower, ".war"):
			ext = "war"
		case strings.HasSuffix(lower, ".aar"):
			ext = "aar"
		case strings.HasSuffix(lower, ".zip"):
			ext = "zip"
		case strings.HasSuffix(lower, ".tar.gz"):
			ext = "tar.gz"
		case strings.HasSuffix(lower, ".module"): // Gradle metadata, usually skip, but allow
			ext = "module"
		default:
			return nil
		}

		dir := filepath.Dir(path)
		version := filepath.Base(dir)
		artifactID := filepath.Base(filepath.Dir(dir))
		groupPath := filepath.Dir(filepath.Dir(dir))
		if artifactID == "." || version == "." {
			return nil
		}

		// Parse classifier from filename: <artifactId>-<version>[-classifier].ext
		base := strings.TrimSuffix(name, "."+ext)
		// handle multi-part ext like .tar.gz
		if ext == "tar.gz" {
			base = strings.TrimSuffix(name, ".tar.gz")
		}
		prefix := fmt.Sprintf("%s-%s", artifactID, version)
		if !strings.HasPrefix(base, prefix) {
			// Non-canonical — skip
			return nil
		}
		classifier := ""
		rest := strings.TrimPrefix(base, prefix)
		if strings.HasPrefix(rest, "-") && len(rest) > 1 {
			classifier = rest[1:]
		}

		rel, err := filepath.Rel(root, groupPath)
		if err != nil {
			return nil
		}
		groupID := strings.ReplaceAll(rel, string(filepath.Separator), ".")

		k := key{g: groupID, a: artifactID, v: version}
		if acc[k] == nil {
			acc[k] = &artifact{
				GroupID:    groupID,
				ArtifactID: artifactID,
				Version:    version,
				Assets:     []Asset{},
			}
		}
		// Record asset (avoid duplicates)
		acc[k].Assets = append(acc[k].Assets, Asset{
			Path:       path,
			Extension:  ext,
			Classifier: classifier,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Build slice and ensure at least一个主要构件存在（如 jar 或 pom）
	var out []artifact
	for _, a := range acc {
		// 过滤掉没有任何可上传资产的条目（理论上不会发生）
		if len(a.Assets) == 0 {
			continue
		}
		out = append(out, *a)
	}
	return out, nil
}

func uploadArtifact(ctx context.Context, client *http.Client, endpoint string, a artifact, user, pass string) error {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	// Common fields
	_ = writer.WriteField("maven2.groupId", a.GroupID)
	_ = writer.WriteField("maven2.artifactId", a.ArtifactID)
	_ = writer.WriteField("maven2.version", a.Version)

	// Attach assets sequentially: maven2.asset1, maven2.asset2, ...
	assetIndex := 1
	for _, as := range a.Assets {
		fieldFile := fmt.Sprintf("maven2.asset%d", assetIndex)
		filename := filepath.Base(as.Path)

		part, err := writer.CreateFormFile(fieldFile, filename)
		if err != nil {
			return err
		}
		f, err := os.Open(as.Path)
		if err != nil {
			return err
		}
		func() {
			defer f.Close()
			_, err = io.Copy(part, f)
		}()
		if err != nil {
			return err
		}

		_ = writer.WriteField(fmt.Sprintf("maven2.asset%d.extension", assetIndex), as.Extension)
		if as.Classifier != "" {
			_ = writer.WriteField(fmt.Sprintf("maven2.asset%d.classifier", assetIndex), as.Classifier)
		}
		assetIndex++
	}

	if err := writer.Close(); err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return err
	}
	req.SetBasicAuth(user, pass)
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("nexus responded %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	return nil
}
