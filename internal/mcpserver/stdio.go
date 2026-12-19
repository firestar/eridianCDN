package mcpserver

import (
	"context"
	"errors"
	"io"
	"log/slog"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	apiv1 "eridian/api/v1"
	"eridian/internal/buildinfo"
)

// StdioOptions configure RunStdio. Flags win over the environment.
type StdioOptions struct {
	URL            string // else $ERIDIAN_API_URL
	CredentialFile string // else $ERIDIAN_API_CREDENTIAL_FILE, else $ERIDIAN_API_CREDENTIAL
	CAFile         string // else $ERIDIAN_API_CA_FILE
	Getenv         func(string) string
	// In and Out carry the protocol (newline-delimited JSON-RPC). Nothing
	// else may write to Out.
	In  io.Reader
	Out io.Writer
	// Log receives diagnostics (stderr). Never the credential.
	Log     *slog.Logger
	Modules []Module
}

// PrepareStdio resolves configuration into session options. A bad URL or
// CA file is fatal; a missing or unusable credential is not: the server
// then starts with only the anonymous tools, which explain the problem.
func PrepareStdio(o StdioOptions) (SessionOptions, error) {
	get := o.Getenv
	if get == nil {
		get = func(string) string { return "" }
	}
	url := o.URL
	if url == "" {
		url = get(EnvAPIURL)
	}
	ca := o.CAFile
	if ca == "" {
		ca = get(EnvCAFile)
	}
	cred, src, credErr := LoadCredential(o.CredentialFile, get)
	client, err := NewClient(ClientOptions{BaseURL: url, Credential: cred, CAFile: ca,
		UserAgent: UserAgent + "/" + buildinfo.Version()})
	if err != nil {
		return SessionOptions{}, err
	}
	so := SessionOptions{Controller: client, Transport: "stdio", Credential: cred, SetupError: credErr, Logger: o.Log}
	if credErr == nil {
		so.Source = &src
	}
	return so, nil
}

// RunStdio serves one MCP session on o.In/o.Out until the client closes
// the stream or ctx ends.
func RunStdio(ctx context.Context, o StdioOptions) error {
	log := o.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
		o.Log = log
	}
	so, err := PrepareStdio(o)
	if err != nil {
		return err
	}
	if so.SetupError != nil {
		log.Warn("MCP server starting without a usable API credential; only status, identity and discovery tools are available",
			"err", apiv1.Envelope(so.SetupError).Error.Message)
	}
	reg := NewRegistry(o.Modules...)
	server, sess := reg.NewServer(ctx, so)
	ep := so.Controller.Endpoint()
	if _, err := sess.Identity(); err != nil && so.SetupError == nil {
		log.Warn("API credential check failed; tools needing it stay hidden until it succeeds",
			"controller", ep.URL, "err", apiv1.Envelope(err).Error.Message)
	} else if err == nil {
		id, _ := sess.Identity()
		log.Info("MCP server ready", "controller", ep.URL, "credential_id", id.Credential.ID,
			"permissions", id.Credential.EffectivePermissions)
	}
	t := &mcp.IOTransport{Reader: readCloser{o.In}, Writer: writeCloser{o.Out}}
	err = server.Run(ctx, t)
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) || errors.Is(err, mcp.ErrConnectionClosed) {
		return nil
	}
	return err
}

type readCloser struct{ io.Reader }

func (readCloser) Close() error { return nil }

type writeCloser struct{ io.Writer }

func (writeCloser) Close() error { return nil }
