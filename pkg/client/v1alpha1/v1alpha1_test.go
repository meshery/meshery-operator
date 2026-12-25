package v1alpha1

import (
	"context"
	"net/http"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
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

	if got := resolveParameterCodec(b.parameterCodec); got != ParameterCodec {
		t.Fatalf("resolveParameterCodec(b.parameterCodec) = %v, want fallback ParameterCodec %v", got, ParameterCodec)
	}
	if got := resolveParameterCodec(m.parameterCodec); got != ParameterCodec {
		t.Fatalf("resolveParameterCodec(m.parameterCodec) = %v, want fallback ParameterCodec %v", got, ParameterCodec)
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

	scheme := runtime.NewScheme()
	fakeClient := &fake.RESTClient{
		NegotiatedSerializer: serializer.NewCodecFactory(scheme).WithoutConversion(),
		Client: fake.CreateHTTPClient(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       http.NoBody,
			}, nil
		}),
	}

	cNil := New(fakeClient, nil)
	b := cNil.Brokers("test")
	m := cNil.MeshSyncs("test")

	codecMu.RLock()
	gotAfterNil := ParameterCodec
	codecMu.RUnlock()
	if gotAfterNil != nil {
		t.Fatalf("ParameterCodec after nil New = %v, want nil", gotAfterNil)
	}

	codec := runtime.NewParameterCodec(scheme)
	New(fakeClient, codec)

	codecMu.RLock()
	gotAfterValid := ParameterCodec
	codecMu.RUnlock()
	if gotAfterValid != codec {
		t.Fatalf("ParameterCodec after valid New = %v, want %v", gotAfterValid, codec)
	}

	if got := resolveParameterCodec(b.(*broker).parameterCodec); got != codec {
		t.Fatalf("resolveParameterCodec(b.parameterCodec) = %v, want %v", got, codec)
	}
	if got := resolveParameterCodec(m.(*meshsync).parameterCodec); got != codec {
		t.Fatalf("resolveParameterCodec(m.parameterCodec) = %v, want %v", got, codec)
	}

	// Verify request execution resolves the fallback codec at call time without panicking.
	_, _ = b.Get(context.Background(), "test-broker", metav1.GetOptions{})
	_, _ = m.Get(context.Background(), "test-meshsync", metav1.GetOptions{})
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
				b := fallbackClient.Brokers("default").(*broker)
				m := fallbackClient.MeshSyncs("default").(*meshsync)
				_ = resolveParameterCodec(b.parameterCodec)
				_ = resolveParameterCodec(m.parameterCodec)
			}
		}()
	}
	wg.Wait()
}
