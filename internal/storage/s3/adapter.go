package s3

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/logging"
)

// S3API is the client used by the transfer manager and staging cleanup.
type S3API interface {
	transfermanager.S3APIClient
	DeleteObject(context.Context, *awss3.DeleteObjectInput, ...func(*awss3.Options)) (*awss3.DeleteObjectOutput, error)
}

var _ S3API = (*awss3.Client)(nil)

// Adapter owns the validated settings and, when constructed with the default
// SDK client, its HTTP transport.
type Adapter struct {
	cfg      Config
	client   S3API
	http     *http.Client
	shutdown context.Context
	cancel   context.CancelFunc
}

// New binds an S3 client without making a bucket or object request. A nil
// client uses the AWS default credential chain. An injected client is
// caller-owned.
func New(ctx context.Context, cfg Config, client S3API) (*Adapter, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if ctx == nil {
		return nil, errors.New("S3 client requires a context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	shutdown, cancel := context.WithCancel(context.Background())
	adapter := &Adapter{cfg: cfg, client: client, shutdown: shutdown, cancel: cancel}
	if client != nil {
		return adapter, nil
	}

	loadCtx, stop := context.WithTimeout(ctx, cfg.RequestTimeout)
	defer stop()
	sdkConfig, err := awsconfig.LoadDefaultConfig(loadCtx,
		awsconfig.WithRegion(cfg.Region),
		awsconfig.WithLogger(logging.Nop{}),
		awsconfig.WithClientLogMode(0),
	)
	if err != nil {
		cancel()
		return nil, safeCredentialError(loadCtx, "configure S3 client")
	}
	if err := loadCtx.Err(); err != nil {
		cancel()
		return nil, err
	}

	clientHTTP := &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
		},
		Timeout: cfg.RequestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	httpClient := &ownedHTTPClient{client: clientHTTP, shutdown: shutdown}
	if cfg.AllowInsecureLoopback {
		// Validate already requires a numeric loopback origin and path style.
		endpoint, _ := url.Parse(cfg.Endpoint)
		httpClient.loopback = endpoint.Host
	}
	adapter.http = clientHTTP
	sdkConfig.HTTPClient = httpClient
	if sdkConfig.Credentials != nil {
		sdkConfig.Credentials = redactedCredentials{CredentialsProvider: sdkConfig.Credentials, shutdown: shutdown}
	}
	adapter.client = awss3.NewFromConfig(sdkConfig, func(options *awss3.Options) {
		// AWS endpoint environment variables and profiles do not override the
		// configured endpoint boundary. The default uses AWS endpoint rules.
		options.BaseEndpoint = nil
		if cfg.Endpoint != "" {
			options.BaseEndpoint = aws.String(strings.TrimSuffix(cfg.Endpoint, "/"))
		}
		options.UsePathStyle = cfg.PathStyle
	})
	return adapter, nil
}

// Close cancels requests and releases idle connections owned by the adapter.
func (a *Adapter) Close() error {
	if a == nil || a.cancel == nil {
		return nil
	}
	a.cancel()
	if a.http != nil {
		a.http.CloseIdleConnections()
	}
	return nil
}

type redactedCredentials struct {
	aws.CredentialsProvider
	shutdown context.Context
}

func (p redactedCredentials) Retrieve(ctx context.Context) (aws.Credentials, error) {
	if p.shutdown.Err() != nil {
		return aws.Credentials{}, os.ErrClosed
	}
	ctx, release := requestContext(ctx, p.shutdown)
	defer release()
	credentials, err := p.CredentialsProvider.Retrieve(ctx)
	if p.shutdown.Err() != nil {
		return aws.Credentials{}, os.ErrClosed
	}
	if err != nil {
		return aws.Credentials{}, safeCredentialError(ctx, "retrieve S3 credentials")
	}
	return credentials, nil
}

func safeCredentialError(ctx context.Context, operation string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New(operation + ": AWS credential configuration failed")
}

type ownedHTTPClient struct {
	client   *http.Client
	shutdown context.Context
	loopback string
}

func (h *ownedHTTPClient) Do(request *http.Request) (*http.Response, error) {
	if h.shutdown.Err() != nil {
		return nil, os.ErrClosed
	}
	if request.URL.Scheme != "https" &&
		(request.URL.Scheme != "http" || h.loopback == "" || request.URL.Host != h.loopback) {
		return nil, errors.New("S3 request endpoint was not authorized")
	}
	ctx, release := requestContext(request.Context(), h.shutdown)
	response, err := h.client.Do(request.WithContext(ctx))
	if err != nil {
		release()
		return nil, err
	}
	response.Body = &responseBody{ReadCloser: response.Body, release: release}
	return response, nil
}

func requestContext(ctx, shutdown context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(shutdown, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

type responseBody struct {
	io.ReadCloser
	release func()
}

func (b *responseBody) Close() error {
	defer b.release()
	return b.ReadCloser.Close()
}
