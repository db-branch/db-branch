// Package clientapp wires remote HTTPS transport, config, and keychain into cli.App.
package clientapp

import (
	"context"
	"errors"
	"net"
	"net/url"

	"github.com/db-branch/db-branch/internal/infrastructure/clientcfg"
	"github.com/db-branch/db-branch/internal/infrastructure/keychain"
	"github.com/db-branch/db-branch/internal/infrastructure/remotehttp"
	"github.com/db-branch/db-branch/internal/infrastructure/tunnelws"
	"github.com/db-branch/db-branch/internal/interface/cli"
)

// Configure populates remote client hooks on a without importing server-side packages.
func Configure(a *cli.App) {
	a.NewClientStores = func(configPath string) (cli.ClientConfigStore, cli.SecretStore, error) {
		p, err := clientcfg.ResolvePath(configPath)
		if err != nil {
			return nil, nil, err
		}
		return cli.FileClientConfigStore(p), keychain.New(clientcfg.CredentialsPath(p)), nil
	}
	a.RemoteClient = func(opts cli.RemoteOptions) (cli.Client, error) {
		return remotehttp.NewClient(remotehttp.Options{
			URL:          opts.URL,
			Token:        opts.Token,
			CACert:       opts.CACert,
			PinnedSHA256: opts.PinnedSHA256,
		})
	}
	a.OAuthJSON = func(ctx context.Context, opts cli.RemoteOptions, path string, in, out any) error {
		return remotehttp.DoUnauthenticatedJSON(ctx, remotehttp.Options{
			URL:          opts.URL,
			CACert:       opts.CACert,
			PinnedSHA256: opts.PinnedSHA256,
		}, "POST", path, in, out)
	}
	a.OAuthPostForm = func(ctx context.Context, opts cli.RemoteOptions, path string, form url.Values, out any) error {
		return remotehttp.PostForm(ctx, remotehttp.Options{
			URL:          opts.URL,
			CACert:       opts.CACert,
			PinnedSHA256: opts.PinnedSHA256,
		}, path, form, out)
	}
	a.ProbeTLS = func(ctx context.Context, rawURL, caCert, expectedSHA256 string) (cli.CertSummary, error) {
		info, err := remotehttp.ProbeTLS(ctx, rawURL, caCert, expectedSHA256)
		var uce *remotehttp.UntrustedCertError
		if errors.As(err, &uce) {
			sum := toSummary(uce.Cert)
			return sum, &cli.UntrustedCertError{Cert: sum, Err: uce.Err}
		}
		if err != nil {
			return cli.CertSummary{}, err
		}
		return toSummary(info), nil
	}
	a.DialTunnel = func(ctx context.Context, opts cli.TunnelDialOptions) (cli.TunnelSession, error) {
		tlsCfg, err := remotehttp.BuildTLSConfig(opts.Remote.URL, opts.Remote.CACert, opts.Remote.PinnedSHA256)
		if err != nil {
			return nil, err
		}
		wsURL, err := tunnelws.WebSocketURLFromHTTP(opts.Remote.URL, opts.WSPath)
		if err != nil {
			return nil, err
		}
		wsClient, err := tunnelws.Dial(ctx, tunnelws.DialOptions{
			EndpointURL: wsURL,
			BearerToken: opts.Remote.Token,
			Ticket:      opts.Ticket,
			TLSConfig:   tlsCfg,
		})
		if err != nil {
			return nil, err
		}
		ln, err := net.Listen("tcp", opts.LocalListen)
		if err != nil {
			_ = wsClient.Close()
			return nil, err
		}
		return &wiredTunnelSession{ln: ln, client: wsClient, postgresTLS: opts.PostgresTLS}, nil
	}
}

type wiredTunnelSession struct {
	ln          net.Listener
	client      *tunnelws.Client
	postgresTLS bool
}

func (s *wiredTunnelSession) Addr() string { return s.ln.Addr().String() }
func (s *wiredTunnelSession) Serve(ctx context.Context) error {
	return s.client.ServeListenerWithOptions(ctx, s.ln, tunnelws.ListenerOptions{PostgresTLS: s.postgresTLS})
}
func (s *wiredTunnelSession) Close() error {
	lerr := s.ln.Close()
	cerr := s.client.Close()
	return errors.Join(lerr, cerr)
}

func toSummary(c remotehttp.CertInfo) cli.CertSummary {
	return cli.CertSummary{
		Subject:     c.Subject,
		Issuer:      c.Issuer,
		NotBefore:   c.NotBefore,
		NotAfter:    c.NotAfter,
		SANs:        c.SANs,
		SHA256:      c.SHA256,
		SANMismatch: c.SANMismatch,
	}
}
