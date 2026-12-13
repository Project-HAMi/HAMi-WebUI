package internal

import (
	"context"
	"errors"
	"os"
	"time"
	"vgpu/internal/conf"
	"vgpu/internal/data/prom"

	"github.com/go-kratos/kratos/v2/config"
	"github.com/go-kratos/kratos/v2/config/file"
	"github.com/go-kratos/kratos/v2/log"
	"github.com/google/wire"
)

// ProviderSet is data providers.
var ProviderSet = wire.NewSet(NewConfig, NewLogger, NewPromClient)

type staticConfigSource struct {
	kvs []*config.KeyValue
}

func (s staticConfigSource) Load() ([]*config.KeyValue, error) {
	out := make([]*config.KeyValue, len(s.kvs))
	for i, kv := range s.kvs {
		if kv == nil {
			continue
		}
		cp := *kv
		cp.Value = append([]byte(nil), kv.Value...)
		out[i] = &cp
	}
	return out, nil
}

func (s staticConfigSource) Watch() (config.Watcher, error) {
	return noopConfigWatcher{}, nil
}

type noopConfigWatcher struct{}

func (noopConfigWatcher) Next() ([]*config.KeyValue, error) { return nil, context.Canceled }
func (noopConfigWatcher) Stop() error                       { return nil }

func NewConfig(path string) (*conf.Bootstrap, error) {
	kvs, err := file.NewSource(path).Load()
	if err != nil {
		return nil, err
	}
	return loadConfigFromSnapshot(kvs)
}

func loadConfigFromSnapshot(kvs []*config.KeyValue) (*conf.Bootstrap, error) {
	source := staticConfigSource{kvs: kvs}
	c := config.New(config.WithSource(source))
	defer c.Close()

	if err := c.Load(); err != nil {
		return nil, err
	}
	var bc conf.Bootstrap
	if err := c.Scan(&bc); err != nil {
		return nil, err
	}
	if bc.Prometheus != nil && len(bc.Prometheus.ExternalLabelMatchers) > 0 {
		literalMatchers, err := loadLiteralExternalLabelMatchers(source)
		if err != nil {
			return nil, err
		}
		if len(literalMatchers) == 0 {
			return nil, errors.New("prometheus.external_label_matchers disappeared during literal config parse")
		}
		bc.Prometheus.ExternalLabelMatchers = literalMatchers
	}
	return &bc, nil
}

// loadLiteralExternalLabelMatchers reads prometheus.external_label_matchers from
// the same configuration snapshot without Kratos's default "${...}" placeholder
// expansion, preserving placeholder resolution for all other fields.
func loadLiteralExternalLabelMatchers(source config.Source) (map[string]string, error) {
	raw := config.New(
		config.WithSource(source),
		config.WithResolver(func(map[string]any) error { return nil }),
	)
	defer func() { _ = raw.Close() }()
	if err := raw.Load(); err != nil {
		return nil, err
	}
	var matchers map[string]string
	if err := raw.Value("prometheus.external_label_matchers").Scan(&matchers); err != nil {
		return nil, err
	}
	return matchers, nil
}

func NewLogger() log.Logger {
	return log.With(log.NewStdLogger(os.Stdout),
		"ts", log.DefaultTimestamp,
		"caller", log.DefaultCaller,
	)
}

func NewPromClient(c *conf.Bootstrap, logger log.Logger) *prom.Client {
	timeout, err := time.ParseDuration(c.Prometheus.Timeout)
	if err != nil {
		panic(err)
	}
	httpConfig := prom.HTTPConfig{
		LegacyAuthorization:   c.Prometheus.Auth,
		ExternalLabelMatchers: c.Prometheus.ExternalLabelMatchers,
	}
	if len(c.Prometheus.Headers) > 0 {
		httpConfig.Headers = make(map[string]string, len(c.Prometheus.Headers))
		for name, header := range c.Prometheus.Headers {
			httpConfig.Headers[name] = header.GetValueFile()
		}
	}
	if c.Prometheus.Tls != nil {
		httpConfig.TLS = prom.TLSConfig{
			CAFile:             c.Prometheus.Tls.CaFile,
			CertFile:           c.Prometheus.Tls.CertFile,
			KeyFile:            c.Prometheus.Tls.KeyFile,
			ServerName:         c.Prometheus.Tls.ServerName,
			InsecureSkipVerify: c.Prometheus.Tls.InsecureSkipVerify,
		}
	}
	if c.Prometheus.Authorization != nil {
		httpConfig.Authorization = &prom.AuthorizationConfig{
			Type:            c.Prometheus.Authorization.Type,
			CredentialsFile: c.Prometheus.Authorization.CredentialsFile,
		}
	}
	if c.Prometheus.BasicAuth != nil {
		httpConfig.BasicAuth = &prom.BasicAuthConfig{
			UsernameFile: c.Prometheus.BasicAuth.UsernameFile,
			PasswordFile: c.Prometheus.BasicAuth.PasswordFile,
		}
	}
	client, err := prom.NewClient(c.Prometheus.Address, timeout, httpConfig, logger)
	if err != nil {
		panic(err)
	}
	return client
}
