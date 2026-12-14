package nucleus

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestPageIteratorPullsPagesAndStopsAtNullCursor(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		if requests == 1 {
			_, _ = w.Write([]byte(`{"items":[{"id":"one","project_id":"project-1","name":"first","schema":{},"schema_version":1,"created_at":"now"}],"next_cursor":"cursor-2"}`))
			return
		}
		if got := r.URL.Query().Get("cursor"); got != "cursor-2" {
			t.Errorf("second page cursor=%q", got)
		}
		_, _ = w.Write([]byte(`{"items":[{"id":"two","project_id":"project-1","name":"second","schema":{},"schema_version":1,"created_at":"now"}],"next_cursor":null}`))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	iterator := client.Collections(context.Background(), "token", 1)
	first, ok, err := iterator.Next()
	if err != nil || !ok || first.Name != "first" || requests != 1 {
		t.Fatalf("first Next() = %+v, %v, %v; requests=%d", first, ok, err, requests)
	}
	second, ok, err := iterator.Next()
	if err != nil || !ok || second.Name != "second" || requests != 2 {
		t.Fatalf("second Next() = %+v, %v, %v; requests=%d", second, ok, err, requests)
	}
	if _, ok, err := iterator.Next(); err != nil || ok || requests != 2 {
		t.Fatalf("terminal Next() = ok %v, err %v, requests %d", ok, err, requests)
	}
}

func TestPageIteratorSkipsEmptyIntermediatePages(t *testing.T) {
	page := 0
	iterator := NewPageIterator(context.Background(), func(_ context.Context, cursor string) ([]int, *string, error) {
		page++
		switch page {
		case 1:
			if cursor != "" {
				t.Fatalf("first cursor=%q", cursor)
			}
			next := "cursor-2"
			return nil, &next, nil
		case 2:
			if cursor != "cursor-2" {
				t.Fatalf("second cursor=%q", cursor)
			}
			next := "cursor-3"
			return []int{3}, &next, nil
		default:
			return []int{4}, nil, nil
		}
	})
	for want := 3; want <= 4; want++ {
		got, ok, err := iterator.Next()
		if err != nil || !ok || got != want {
			t.Fatalf("Next() = %d, %v, %v; want %d", got, ok, err, want)
		}
	}
	if _, ok, err := iterator.Next(); err != nil || ok || page != 3 {
		t.Fatalf("terminal Next() = %v, %v, pages=%d", ok, err, page)
	}
}

func TestPageIteratorRejectsRepeatedCursor(t *testing.T) {
	iterator := NewPageIterator(context.Background(), func(_ context.Context, cursor string) ([]int, *string, error) {
		if cursor == "" {
			next := "same"
			return []int{1}, &next, nil
		}
		next := "same"
		return []int{2}, &next, nil
	})
	if _, ok, err := iterator.Next(); err != nil || !ok {
		t.Fatalf("first item: ok=%v err=%v", ok, err)
	}
	if _, ok, err := iterator.Next(); err == nil || ok {
		t.Fatalf("repeated cursor: ok=%v err=%v", ok, err)
	}
}

func TestPageIteratorCancellationAndFetchError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	iterator := NewPageIterator(ctx, func(context.Context, string) ([]int, *string, error) {
		return []int{1}, nil, nil
	})
	cancel()
	if _, ok, err := iterator.Next(); !errors.Is(err, context.Canceled) || ok {
		t.Fatalf("canceled Next() = ok %v err %v", ok, err)
	}
	wantErr := errors.New("fetch failed")
	failed := NewPageIterator(context.Background(), func(context.Context, string) ([]int, *string, error) {
		return nil, nil, wantErr
	})
	if _, ok, err := failed.Next(); !errors.Is(err, wantErr) || ok {
		t.Fatalf("failed Next() = ok %v err %v", ok, err)
	}
}

func TestPageIteratorResourceMethodsPropagateCursorAndLimit(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Query().Get("limit") != "2" || r.Header.Get("Authorization") != "Bearer token" {
			t.Errorf("query=%s authorization=%q", r.URL.RawQuery, r.Header.Get("Authorization"))
		}
		if calls == 1 {
			_, _ = w.Write([]byte(`{"items":[{"id":"one","project_id":"project-1","name":"first","schema":{},"schema_version":1,"created_at":"now"}],"next_cursor":"next"}`))
			return
		}
		if r.URL.Query().Get("cursor") != "next" {
			t.Errorf("cursor=%q", r.URL.Query().Get("cursor"))
		}
		_, _ = w.Write([]byte(`{"items":[],"next_cursor":null}`))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	iterator := client.Collections(context.Background(), "token", 2)
	if _, ok, err := iterator.Next(); err != nil || !ok {
		t.Fatalf("first Next(): ok=%v err=%v", ok, err)
	}
	if _, ok, err := iterator.Next(); err != nil || ok || calls != 2 {
		t.Fatalf("terminal Next(): ok=%v err=%v calls=%s", ok, err, strconv.Itoa(calls))
	}
}
