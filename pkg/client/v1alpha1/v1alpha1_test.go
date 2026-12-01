package v1alpha1

import (
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest/fake"
)

func TestParameterCodecConcurrentAccess(t *testing.T) {
	scheme := runtime.NewScheme()
	fakeClient := &fake.RESTClient{}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				codec := runtime.NewParameterCodec(scheme)
				c := New(fakeClient, codec)
				b := c.Brokers("default").(*broker)
				m := c.MeshSyncs("default").(*meshsync)
				if b.parameterCodec != codec {
					t.Errorf("broker parameterCodec = %v, want %v", b.parameterCodec, codec)
				}
				if m.parameterCodec != codec {
					t.Errorf("meshsync parameterCodec = %v, want %v", m.parameterCodec, codec)
				}
			}
		}()
	}
	wg.Wait()
}

func TestParameterCodecInstanceScoped(t *testing.T) {
	fakeClient := &fake.RESTClient{}
	codec1 := runtime.NewParameterCodec(runtime.NewScheme())
	codec2 := runtime.NewParameterCodec(runtime.NewScheme())

	c1 := New(fakeClient, codec1)
	c2 := New(fakeClient, codec2)

	if c1.parameterCodec != codec1 {
		t.Fatalf("c1.parameterCodec = %v, want %v", c1.parameterCodec, codec1)
	}
	if c2.parameterCodec != codec2 {
		t.Fatalf("c2.parameterCodec = %v, want %v", c2.parameterCodec, codec2)
	}
	if c1.parameterCodec == c2.parameterCodec {
		t.Fatal("c1 and c2 unexpectedly share the same parameterCodec instance")
	}

	b1 := c1.Brokers("test").(*broker)
	b2 := c2.Brokers("test").(*broker)
	if b1.parameterCodec != codec1 {
		t.Fatalf("b1.parameterCodec = %v, want %v", b1.parameterCodec, codec1)
	}
	if b2.parameterCodec != codec2 {
		t.Fatalf("b2.parameterCodec = %v, want %v", b2.parameterCodec, codec2)
	}

	m1 := c1.MeshSyncs("test").(*meshsync)
	m2 := c2.MeshSyncs("test").(*meshsync)
	if m1.parameterCodec != codec1 {
		t.Fatalf("m1.parameterCodec = %v, want %v", m1.parameterCodec, codec1)
	}
	if m2.parameterCodec != codec2 {
		t.Fatalf("m2.parameterCodec = %v, want %v", m2.parameterCodec, codec2)
	}
}

func TestParameterCodecFallback(t *testing.T) {
	fakeClient := &fake.RESTClient{}
	fallbackClient := &CoreClient{restClient: fakeClient}

	b := fallbackClient.Brokers("test").(*broker)
	m := fallbackClient.MeshSyncs("test").(*meshsync)

	if b.parameterCodec != ParameterCodec {
		t.Fatalf("b.parameterCodec = %v, want fallback ParameterCodec %v", b.parameterCodec, ParameterCodec)
	}
	if m.parameterCodec != ParameterCodec {
		t.Fatalf("m.parameterCodec = %v, want fallback ParameterCodec %v", m.parameterCodec, ParameterCodec)
	}
}

func resetParameterCodecForTest(t *testing.T) {
	t.Helper()
	codecMu.Lock()
	prev := ParameterCodec
	ParameterCodec = nil
	codecMu.Unlock()
	t.Cleanup(func() {
		codecMu.Lock()
		ParameterCodec = prev
		codecMu.Unlock()
	})
}

func TestParameterCodecNilFirstFallback(t *testing.T) {
	resetParameterCodecForTest(t)

	fakeClient := &fake.RESTClient{}
	cNil := New(fakeClient, nil)

	codecMu.RLock()
	gotAfterNil := ParameterCodec
	codecMu.RUnlock()
	if gotAfterNil != nil {
		t.Fatalf("ParameterCodec after nil New = %v, want nil", gotAfterNil)
	}

	codec := runtime.NewParameterCodec(runtime.NewScheme())
	New(fakeClient, codec)

	codecMu.RLock()
	gotAfterValid := ParameterCodec
	codecMu.RUnlock()
	if gotAfterValid != codec {
		t.Fatalf("ParameterCodec after valid New = %v, want %v", gotAfterValid, codec)
	}

	b := cNil.Brokers("test").(*broker)
	m := cNil.MeshSyncs("test").(*meshsync)
	if b.parameterCodec != codec {
		t.Fatalf("b.parameterCodec = %v, want %v", b.parameterCodec, codec)
	}
	if m.parameterCodec != codec {
		t.Fatalf("m.parameterCodec = %v, want %v", m.parameterCodec, codec)
	}
}

func TestParameterCodecFallbackConcurrent(t *testing.T) {
	resetParameterCodecForTest(t)

	scheme := runtime.NewScheme()
	fakeClient := &fake.RESTClient{}
	fallbackClient := &CoreClient{restClient: fakeClient}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_ = New(fakeClient, runtime.NewParameterCodec(scheme))
			}
		}()

		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_ = fallbackClient.Brokers("default")
				_ = fallbackClient.MeshSyncs("default")
			}
		}()
	}
	wg.Wait()
}
