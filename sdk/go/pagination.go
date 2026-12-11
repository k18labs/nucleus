package nucleus

import (
	"context"
	"errors"
)

// PageIterator fetches cursor pages on demand and yields one item per Next
// call. It does not prefetch; memory use is bounded to the current page.
type PageIterator[T any] struct {
	ctx       context.Context
	fetch     func(context.Context, string) ([]T, *string, error)
	cursor    string
	items     []T
	index     int
	started   bool
	done      bool
	seen      map[string]struct{}
	seenOrder []string
}

// NewPageIterator creates an iterator for a caller-supplied page fetcher.
// The fetcher receives the opaque cursor returned by the prior page.
func NewPageIterator[T any](ctx context.Context, fetch func(context.Context, string) ([]T, *string, error)) *PageIterator[T] {
	return &PageIterator[T]{ctx: ctx, fetch: fetch}
}

// Next returns the next item, whether one exists, and any page or context error.
func (i *PageIterator[T]) Next() (T, bool, error) {
	var zero T
	if i == nil || i.done {
		return zero, false, nil
	}
	if i.ctx == nil || i.fetch == nil {
		i.done = true
		return zero, false, errors.New("nucleus: page iterator requires a context and fetch function")
	}
	for i.index >= len(i.items) {
		if err := i.ctx.Err(); err != nil {
			i.done = true
			return zero, false, err
		}
		if i.started && i.cursor == "" {
			i.done = true
			return zero, false, nil
		}
		items, next, err := i.fetch(i.ctx, i.cursor)
		if err != nil {
			i.done = true
			return zero, false, err
		}
		if next != nil {
			if *next == "" {
				i.done = true
				return zero, false, errors.New("nucleus: page iterator received an empty continuation cursor")
			}
			if _, exists := i.seen[*next]; exists || *next == i.cursor {
				i.done = true
				return zero, false, errors.New("nucleus: page iterator received a repeated continuation cursor")
			}
			if i.seen == nil {
				i.seen = make(map[string]struct{}, 64)
			}
			if len(i.seenOrder) == 64 {
				delete(i.seen, i.seenOrder[0])
				copy(i.seenOrder, i.seenOrder[1:])
				i.seenOrder = i.seenOrder[:63]
			}
			i.seenOrder = append(i.seenOrder, *next)
			i.seen[*next] = struct{}{}
		}
		i.started = true
		i.items = items
		i.index = 0
		if next == nil {
			i.cursor = ""
		} else {
			i.cursor = *next
		}
		if len(i.items) == 0 && next == nil {
			i.done = true
			return zero, false, nil
		}
		if len(i.items) == 0 {
			continue
		}
	}
	item := i.items[i.index]
	i.index++
	return item, true, nil
}

// Close stops iteration and releases the current page buffer.
func (i *PageIterator[T]) Close() {
	if i == nil {
		return
	}
	i.done = true
	i.items = nil
	i.cursor = ""
	i.seen = nil
	i.seenOrder = nil
}

func cursorPageIterator[T any](ctx context.Context, fetch func(context.Context, string) ([]T, *string, error)) *PageIterator[T] {
	return NewPageIterator(ctx, fetch)
}
