package v1alpha1

import (
	"sync"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
)

var (
	ParameterCodec runtime.ParameterCodec
	codecOnce      sync.Once
)

type CoreInterface interface {
	RESTClient() rest.Interface
	BrokersGetter
	MeshSyncsGetter
}

type CoreClient struct {
	restClient     rest.Interface
	parameterCodec runtime.ParameterCodec
}

func New(c rest.Interface, codec runtime.ParameterCodec) *CoreClient {
	codecOnce.Do(func() {
		if ParameterCodec == nil {
			ParameterCodec = codec
		}
	})
	return &CoreClient{
		restClient:     c,
		parameterCodec: codec,
	}
}

func (c *CoreClient) Brokers(namespace string) BrokerInterface {
	return newBrokers(c, namespace)
}

func (c *CoreClient) MeshSyncs(namespace string) MeshSyncInterface {
	return newMeshSyncs(c, namespace)
}

func (c *CoreClient) RESTClient() rest.Interface {
	return c.restClient
}
