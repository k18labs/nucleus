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
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/endpointcreds"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/logging"
	"github.com/aws/smithy-go/middleware"
)

// S3API is the client used by the transfer manager and staging cleanup.
type S3API interface {
	transfermanager.S3APIClient
	CopyObject(context.Context, *awss3.CopyObjectInput, ...func(*awss3.Options)) (*awss3.CopyObjectOutput, error)
	DeleteObject(context.Context, *awss3.DeleteObjectInput, ...func(*awss3.Options)) (*awss3.DeleteObjectOutput, error)
	GetObject(context.Context, *awss3.GetObjectInput, ...func(*awss3.Options)) (*awss3.GetObjectOutput, error)
	HeadObject(context.Context, *awss3.HeadObjectInput, ...func(*awss3.Options)) (*awss3.HeadObjectOutput, error)
	ListObjectsV2(context.Context, *awss3.ListObjectsV2Input, ...func(*awss3.Options)) (*awss3.ListObjectsV2Output, error)
	ListMultipartUploads(context.Context, *awss3.ListMultipartUploadsInput, ...func(*awss3.Options)) (*awss3.ListMultipartUploadsOutput, error)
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
	now      func() time.Time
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
	adapter := &Adapter{cfg: cfg, client: client, shutdown: shutdown, cancel: cancel, now: time.Now}
	if client != nil {
		return adapter, nil
	}

	loadCtx, stop := context.WithTimeout(ctx, cfg.RequestTimeout)
	defer stop()
	// Keep the SDK's credential endpoint and trust configuration semantics.
	// The buildable transport also lets the SDK apply its AWS_CA_BUNDLE settings.
	credentialHTTP := awshttp.NewBuildableClient().WithTimeout(cfg.RequestTimeout).
		WithTransportOptions(func(transport *http.Transport) {
			transport.DisableKeepAlives = true
		})
	sdkConfig, err := awsconfig.LoadDefaultConfig(loadCtx,
		awsconfig.WithRegion(cfg.Region),
		awsconfig.WithLogger(logging.Nop{}),
		awsconfig.WithClientLogMode(0),
		awsconfig.WithHTTPClient(credentialHTTP),
		awsconfig.WithEndpointCredentialOptions(func(options *endpointcreds.Options) {
			options.HTTPClient = credentialHTTP
		}),
		awsconfig.WithAPIOptions([]func(*middleware.Stack) error{boundCredentialRequests(shutdown, cfg.RequestTimeout)}),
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
	serviceConfig := sdkConfig.Copy()
	serviceConfig.HTTPClient = httpClient
	// Credential responses are decoded inside their operation. Object
	// responses instead retain their deadline and cancellation until closed.
	serviceConfig.APIOptions = nil
	if serviceConfig.Credentials != nil {
		serviceConfig.Credentials = redactedCredentials{CredentialsProvider: serviceConfig.Credentials, shutdown: shutdown}
	}
	adapter.client = awss3.NewFromConfig(serviceConfig, func(options *awss3.Options) {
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

func boundCredentialRequests(shutdown context.Context, timeout time.Duration) func(*middleware.Stack) error {
	return func(stack *middleware.Stack) error {
		return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("NucleusCredentialDeadline",
			func(ctx context.Context, input middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
				if shutdown.Err() != nil {
					return middleware.InitializeOutput{}, middleware.Metadata{}, os.ErrClosed
				}
				// The SDK cache may detach a shared refresh from the waiter.
				// Attach the adapter lifetime at the credential service itself.
				ctx, release := requestContext(ctx, shutdown)
				defer release()
				ctx, cancel := context.WithTimeout(ctx, timeout)
				defer cancel()
				return next.HandleInitialize(ctx, input)
			}), middleware.Before)
	}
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
