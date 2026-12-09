package grpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"github.com/k18labs/nucleus/internal/gateway"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

type captureStream struct{ metadata.MD }

func (s *captureStream) Method() string                 { return v1.AuthService_GetMe_FullMethodName }
func (s *captureStream) SetHeader(m metadata.MD) error  { s.MD = metadata.Join(s.MD, m); return nil }
func (s *captureStream) SendHeader(m metadata.MD) error { return s.SetHeader(m) }
func (s *captureStream) SetTrailer(metadata.MD) error   { return nil }

func TestInterceptorsCapDeadlinesRedactErrorsAndLogRequestID(t *testing.T) {
	var log bytes.Buffer
	s := service{maxBytes: 64, logger: slog.New(slog.NewJSONHandler(&log, nil))}
	info := &grpc.UnaryServerInfo{FullMethod: v1.AuthService_GetMe_FullMethodName}
	stream := new(captureStream)
	ctx := grpc.NewContextWithServerTransportStream(t.Context(), stream)
	ctx = metadata.NewIncomingContext(ctx, metadata.Pairs("authorization", "Bearer very-secret-value", "x-request-id", "untrusted"))
	req := &v1.ProjectRequest{ProjectId: "unverified-project"}
	_, err := s.observe(ctx, req, info, func(ctx context.Context, req any) (any, error) {
		return s.guard(ctx, req, info, func(ctx context.Context, _ any) (any, error) {
			deadline, ok := ctx.Deadline()
			remaining := time.Until(deadline)
			if !ok || remaining <= 29*time.Second || remaining > gateway.HandlerTimeout {
				t.Fatalf("deadline remaining %v", remaining)
			}
			return nil, errors.New("private dependency detail")
		})
	})
	if status.Code(err) != codes.Unavailable || status.Convert(err).Message() != "Service unavailable." {
		t.Fatal(err)
	}
	var event map[string]any
	if err := json.Unmarshal(log.Bytes(), &event); err != nil {
		t.Fatal(err)
	}
	ids := stream.Get("x-request-id")
	if len(ids) != 1 || ids[0] == "" || ids[0] != event["request_id"] || event["operation"] != info.FullMethod || event["outcome"] != "Unavailable" || event["duration"] == nil {
		t.Fatal(event)
	}
	for _, secret := range []string{"very-secret-value", "private dependency detail", "untrusted", "unverified-project"} {
		if strings.Contains(log.String(), secret) {
			t.Fatalf("request contents in telemetry")
		}
	}
}

func TestOnlyEnabledServicesRegistered(t *testing.T) {
	s := New(nil, nil, nil, nil, 1024, nil, slog.Default(), nil, "http://localhost")
	defer s.Stop()
	services := s.GetServiceInfo()
	if len(services) != 3 || len(services["nucleus.v1.AdminService"].Methods) != 16 || len(services["nucleus.v1.AuthService"].Methods) != 11 || len(services["nucleus.v1.DatabaseService"].Methods) != 7 {
		t.Fatal(services)
	}
}

func TestGuardRejectsSuccessAfterServerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		s := service{maxBytes: 64, logger: slog.New(slog.NewJSONHandler(&log, nil)), limiter: gateway.NewCredentialLimiter(time.Now)}
		info := &grpc.UnaryServerInfo{FullMethod: v1.AuthService_Refresh_FullMethodName}
		parent := grpc.NewContextWithServerTransportStream(t.Context(), new(captureStream))
		parent = peer.NewContext(parent, &peer.Peer{Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8081}})
		result, err := s.observe(parent, &v1.ProjectRequest{ProjectId: "alpha"}, info, func(ctx context.Context, req any) (any, error) {
			return s.guard(ctx, req, info, func(ctx context.Context, _ any) (any, error) {
				state(ctx).credentialProject = "alpha"
				<-ctx.Done()
				if ctx.Err() != context.DeadlineExceeded || parent.Err() != nil {
					t.Fatal("expected only the server-owned deadline to expire")
				}
				return &v1.Identity{ProjectId: "alpha"}, nil
			})
		})
		if result != nil || status.Code(err) != codes.DeadlineExceeded {
			t.Errorf("got result %v, status %v; want no result and DeadlineExceeded", result, status.Code(err))
		}
		var event struct {
			Outcome string
			Project *string `json:"project_id"`
		}
		if err := json.Unmarshal(log.Bytes(), &event); err != nil {
			t.Fatal(err)
		}
		if event.Project != nil {
			t.Fatal("late credential response included project ID")
		}
		if event.Outcome != "DeadlineExceeded" {
			t.Errorf("logged outcome %q, want DeadlineExceeded", event.Outcome)
		}
	})
}
