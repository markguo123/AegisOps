package controlapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"sync"

	"k8s.io/apiserver/pkg/server/dynamiccertificates"
)

// WorkloadTLS uses the released Kubernetes certificate controllers unchanged.
// It loads installed material only. Issuance and enrollment remain API duties.
type WorkloadTLS struct {
	ca          *dynamiccertificates.DynamicFileCAContent
	certificate *dynamiccertificates.DynamicCertKeyPairContent
	controller  *dynamiccertificates.DynamicServingCertificateController
	base        *tls.Config
}

func NewWorkloadTLS(caFile, certFile, keyFile string) (*WorkloadTLS, error) {
	ca, err := dynamiccertificates.NewDynamicCAContentFromFile("aegisops-internal", caFile)
	if err != nil {
		return nil, errors.New("cannot load internal workload CA")
	}
	cert, err := dynamiccertificates.NewDynamicServingContentFromFiles("aegisops-internal", certFile, keyFile)
	if err != nil {
		return nil, errors.New("cannot load internal workload certificate")
	}
	base := &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert}
	controller := dynamiccertificates.NewDynamicServingCertificateController(base, ca, cert, nil, nil)
	ca.AddListener(controller)
	cert.AddListener(controller)
	if err := controller.RunOnce(); err != nil {
		return nil, errors.New("cannot initialize internal TLS")
	}
	base = base.Clone()
	base.GetConfigForClient = controller.GetConfigForClient
	return &WorkloadTLS{ca: ca, certificate: cert, controller: controller, base: base}, nil
}
func (t *WorkloadTLS) ServerConfig() *tls.Config { return t.base.Clone() }

// EnrollmentServerConfig is API-only: the first certificate exchange uses a
// single-use bootstrap token over server-authenticated HTTPS. Ordinary routes
// still require mTLS in Handler.authenticate. Presented certificates are verified
// even on this listener. Gateway and Worker listeners use ServerConfig instead.
func (t *WorkloadTLS) EnrollmentServerConfig() *tls.Config {
	config := t.ServerConfig()
	config.ClientAuth = tls.VerifyClientCertIfGiven
	config.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		current, err := t.controller.GetConfigForClient(hello)
		if err != nil {
			return nil, err
		}
		current = current.Clone()
		current.ClientAuth = tls.VerifyClientCertIfGiven
		return current, nil
	}
	return config
}
func (t *WorkloadTLS) CurrentClientCAs(context.Context) (*x509.CertPool, error) {
	opts, ok := t.ca.VerifyOptions()
	if !ok || opts.Roots == nil {
		return nil, errors.New("internal trust unavailable")
	}
	return opts.Roots.Clone(), nil
}
func (t *WorkloadTLS) Run(ctx context.Context) {
	var workers sync.WaitGroup
	workers.Go(func() { t.ca.Run(ctx, 1) })
	workers.Go(func() { t.certificate.Run(ctx, 1) })
	workers.Go(func() { t.controller.Run(1, ctx.Done()) })
	<-ctx.Done()
	workers.Wait()
}
