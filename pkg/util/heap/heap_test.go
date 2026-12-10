/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// This file was copied from client-go/tools/cache/heap.go and modified
// for our non thread-safe heap

package heap

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

func testHeapObjectKeyFunc(obj *testHeapObject) string {
	return obj.name
}

type testHeapObject struct {
	name string
	val  int
}

func mkHeapObj(name string, val int) *testHeapObject {
	return &testHeapObject{name: name, val: val}
}

func compareInts(obj1, obj2 *testHeapObject) bool {
	return obj1.val < obj2.val
}

// TestHeapBasic tests Heap invariant
func TestHeapBasic(t *testing.T) {
	h := New(testHeapObjectKeyFunc, compareInts)
	const amount = 500
	var i int

	for i = amount; i > 0; i-- {
		h.PushOrUpdate(mkHeapObj(string([]rune{'a', rune(i)}), i))
	}

	// Make sure that the numbers are popped in ascending order.
	prevNum := 0
	for range amount {
		obj := h.Pop()
		num := obj.val
		// All the items must be sorted.
		if prevNum > num {
			t.Errorf("got %v out of order, last was %v", obj, prevNum)
		}
		prevNum = num
	}
}

// Tests Heap.PushOrUpdate and ensures that heap invariant is preserved after adding items.
func TestHeap_Add(t *testing.T) {
	h := New(testHeapObjectKeyFunc, compareInts)
	h.PushOrUpdate(mkHeapObj("foo", 10))
	h.PushOrUpdate(mkHeapObj("bar", 1))
	h.PushOrUpdate(mkHeapObj("baz", 11))
	h.PushOrUpdate(mkHeapObj("zab", 30))
	h.PushOrUpdate(mkHeapObj("foo", 13)) // This updates "foo".

	item := h.Pop()
	if e, a := 1, item.val; a != e {
		t.Fatalf("expected %d, got %d", e, a)
	}
	item = h.Pop()
	if e, a := 11, item.val; a != e {
		t.Fatalf("expected %d, got %d", e, a)
	}
	h.Delete("baz")                      // Nothing is deleted.
	h.PushOrUpdate(mkHeapObj("foo", 14)) // foo is updated.
	item = h.Pop()
	if e, a := 14, item.val; a != e {
		t.Fatalf("expected %d, got %d", e, a)
	}
	item = h.Pop()
	if e, a := 30, item.val; a != e {
		t.Fatalf("expected %d, got %d", e, a)
	}
}

// TestHeap_PushIfNotPresent tests Heap.PushIfNotPresent and ensures that heap
// invariant is preserved after adding items.
func TestHeap_PushIfNotPresent(t *testing.T) {
	h := New(testHeapObjectKeyFunc, compareInts)
	_ = h.PushIfNotPresent(mkHeapObj("foo", 10))
	_ = h.PushIfNotPresent(mkHeapObj("bar", 1))
	_ = h.PushIfNotPresent(mkHeapObj("baz", 11))
	_ = h.PushIfNotPresent(mkHeapObj("zab", 30))
	_ = h.PushIfNotPresent(mkHeapObj("foo", 13)) // This is not added.

	if len := len(h.data.items); len != 4 {
		t.Errorf("unexpected number of items: %d", len)
	}
	if val := h.data.items["foo"].obj.val; val != 10 {
		t.Errorf("unexpected value: %d", val)
	}
	item := h.Pop()
	if e, a := 1, item.val; a != e {
		t.Fatalf("expected %d, got %d", e, a)
	}
	item = h.Pop()
	if e, a := 10, item.val; a != e {
		t.Fatalf("expected %d, got %d", e, a)
	}
	// bar is already popped. Let's add another one.
	_ = h.PushIfNotPresent(mkHeapObj("bar", 14))
	item = h.Pop()
	if e, a := 11, item.val; a != e {
		t.Fatalf("expected %d, got %d", e, a)
	}
	item = h.Pop()
	if e, a := 14, item.val; a != e {
		t.Fatalf("expected %d, got %d", e, a)
	}
}

// TestHeap_PushOrUpdate tests Heap.PushOrUpdate and ensures that heap
// invariant is preserved after adding/updating items.
func TestHeap_PushOrUpdate(t *testing.T) {
	h := New(testHeapObjectKeyFunc, compareInts)
	h.PushOrUpdate(mkHeapObj("foo", 100))
	h.PushOrUpdate(mkHeapObj("baz", 20))
	h.PushOrUpdate(mkHeapObj("foo", 1)) // This behaves as update.
	h.PushOrUpdate(mkHeapObj("zab", 8)) // This behaves as add.

	if len := len(h.data.items); len != 3 {
		t.Errorf("unexpected number of items: %d", len)
	}
	item := h.Pop()
	if e, a := 1, item.val; a != e {
		t.Fatalf("expected %d, got %d", e, a)
	}
	item = h.Pop()
	if e, a := 8, item.val; a != e {
		t.Fatalf("expected %d, got %d", e, a)
	}
}

// TestHeap_Delete tests Heap.Delete and ensures that heap invariant is
// preserved after deleting items.
func TestHeap_Delete(t *testing.T) {
	h := New(testHeapObjectKeyFunc, compareInts)
	h.PushOrUpdate(mkHeapObj("foo", 10))
	h.PushOrUpdate(mkHeapObj("bar", 1))
	h.PushOrUpdate(mkHeapObj("bal", 31))
	h.PushOrUpdate(mkHeapObj("baz", 11))

	// Delete head. Delete should work with "key" and doesn't care about the value.
	h.Delete("bar")
	item := h.Pop()
	if e, a := 10, item.val; a != e {
		t.Fatalf("expected %d, got %d", e, a)
	}
	h.PushOrUpdate(mkHeapObj("zab", 30))
	h.PushOrUpdate(mkHeapObj("faz", 30))
	len := h.data.Len()
	// Delete non-existing item.
	if h.Delete("non-existent"); len != h.data.Len() {
		t.Fatalf("Didn't expect any item removal")
	}
	// Delete tail.
	h.Delete("bal")
	// Delete one of the items with value 30.
	h.Delete("zab")
	item = h.Pop()
	if e, a := 11, item.val; a != e {
		t.Fatalf("expected %d, got %d", e, a)
	}
	item = h.Pop()
	if e, a := 30, item.val; a != e {
		t.Fatalf("expected %d, got %d", e, a)
	}
	if h.data.Len() != 0 {
		t.Fatalf("expected an empty heap.")
	}
}

// TestHeap_Update tests Heap.PushOrUpdate and ensures that heap invariant is
// preserved after adding items.
func TestHeap_Update(t *testing.T) {
	h := New(testHeapObjectKeyFunc, compareInts)
	h.PushOrUpdate(mkHeapObj("foo", 10))
	h.PushOrUpdate(mkHeapObj("bar", 1))
	h.PushOrUpdate(mkHeapObj("bal", 31))
	h.PushOrUpdate(mkHeapObj("baz", 11))

	// Update an item to a value that should push it to the head.
	h.PushOrUpdate(mkHeapObj("baz", 0))
	if h.data.keys[0] != "baz" || h.data.items["baz"].index != 0 {
		t.Fatalf("expected baz to be at the head")
	}
	item := h.Pop()
	if e, a := 0, item.val; a != e {
		t.Fatalf("expected %d, got %d", e, a)
	}
	// Update bar to push it farther back in the queue.
	h.PushOrUpdate(mkHeapObj("bar", 100))
	if h.data.keys[0] != "foo" || h.data.items["foo"].index != 0 {
		t.Fatalf("expected foo to be at the head")
	}
}

// TestHeap_GetByKey tests Heap.GetByKey and is very similar to TestHeap_Get.
func TestHeap_GetByKey(t *testing.T) {
	h := New(testHeapObjectKeyFunc, compareInts)
	h.PushOrUpdate(mkHeapObj("foo", 10))
	h.PushOrUpdate(mkHeapObj("bar", 1))
	h.PushOrUpdate(mkHeapObj("bal", 31))
	h.PushOrUpdate(mkHeapObj("baz", 11))

	obj := h.GetByKey("baz")
	if obj == nil || obj.val != 11 {
		t.Fatalf("unexpected error in getting element")
	}
	// Get non-existing object.
	if obj = h.GetByKey("non-existing"); obj != nil {
		t.Fatalf("didn't expect to get any object")
	}
}

// TestHeap_List tests Heap.List function.
func TestHeap_List(t *testing.T) {
	h := New(testHeapObjectKeyFunc, compareInts)
	list := h.List()
	if diff := cmp.Diff([]*testHeapObject(nil), list, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("Unexpected list (-want,+got):\n%s", diff)
	}

	wantHeaps := []*testHeapObject{
		mkHeapObj("foo", 10),
		mkHeapObj("bar", 1),
		mkHeapObj("bal", 30),
		mkHeapObj("baz", 11),
		mkHeapObj("faz", 30),
	}
	for _, obj := range wantHeaps {
		h.PushOrUpdate(mkHeapObj(obj.name, obj.val))
	}
	list = h.List()
	if diff := cmp.Diff(wantHeaps, list,
		cmp.AllowUnexported(testHeapObject{}),
		cmpopts.SortSlices(func(a, b *testHeapObject) bool { return a.name < b.name }),
	); diff != "" {
		t.Errorf("Unexpected list (-want,+got):\n%s", diff)
	}
}

// TestHeap_Init verifies that Init re-establishes the heap invariant after the
// ordering values of several items change at once. It mutates every item's value
// in place (a batch reorder, as happens when a LocalQueue fair-sharing weight
// changes and all its workloads move together) and checks that Init restores
// ascending Pop order. Fixing the moved items one by one is unsafe here because
// each heap.Fix assumes only a single item moved.
func TestHeap_Init(t *testing.T) {
	h := New(testHeapObjectKeyFunc, compareInts)
	// Push already-ordered values so the backing array is a valid min-heap
	// laid out as [0, 1, 2, 3].
	for i := range 4 {
		h.PushOrUpdate(mkHeapObj(string(rune('a'+i)), i))
	}

	// Fully reverse every value; the array [0, 1, 2, 3] is now [3, 2, 1, 0],
	// which violates the heap invariant everywhere at once.
	for i := range 4 {
		h.GetByKey(string(rune('a' + i))).val = 3 - i
	}

	h.Init()

	prev := -1
	for h.Len() > 0 {
		obj := h.Pop()
		if obj.val < prev {
			t.Fatalf("Init did not restore heap order: got %d after %d", obj.val, prev)
		}
		prev = obj.val
	}
}

// TestHeap_Peek tests Heap.Peek and ensures that it does not remove the head.
func TestHeap_Peek(t *testing.T) {
	h := New(testHeapObjectKeyFunc, compareInts)
	if item := h.Peek(); item != nil {
		t.Fatalf("expected nil from an empty heap, got %v", item)
	}
	h.PushOrUpdate(mkHeapObj("foo", 10))
	h.PushOrUpdate(mkHeapObj("bar", 1))
	h.PushOrUpdate(mkHeapObj("baz", 11))

	if e, a := 1, h.Peek().val; a != e {
		t.Fatalf("expected %d, got %d", e, a)
	}
	if e, a := 3, h.Len(); a != e {
		t.Fatalf("expected Len %d after Peek, got %d", e, a)
	}
	if e, a := 1, h.Pop().val; a != e {
		t.Fatalf("expected %d, got %d", e, a)
	}
	if e, a := 10, h.Peek().val; a != e {
		t.Fatalf("expected %d, got %d", e, a)
	}
}
