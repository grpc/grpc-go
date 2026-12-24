/*
 *
 * Copyright 2026 gRPC authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 */

package extproc_test

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcinternal "google.golang.org/grpc/internal"
	"google.golang.org/grpc/internal/envconfig"
	"google.golang.org/grpc/internal/grpcsync"
	"google.golang.org/grpc/internal/grpctest"
	"google.golang.org/grpc/internal/stubserver"
	"google.golang.org/grpc/internal/testutils"
	"google.golang.org/grpc/internal/testutils/stats"
	"google.golang.org/grpc/internal/testutils/xds/e2e"
	"google.golang.org/grpc/internal/testutils/xds/e2e/setup"
	"google.golang.org/grpc/internal/xds/bootstrap"
	"google.golang.org/grpc/internal/xds/grpcservice"
	"google.golang.org/grpc/internal/xds/httpfilter/extproc/internal"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"

	v3corepb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	v3listenerpb "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	v3procfilterpb "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	v3httppb "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	v3procservicegrpc "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	v3procservicepb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"

	testgrpc "google.golang.org/grpc/interop/grpc_testing"
	testpb "google.golang.org/grpc/interop/grpc_testing"
)

type s struct {
	grpctest.Tester
}

func Test(t *testing.T) {
	grpctest.RunSubTests(t, s{})
}

const (
	defaultTestTimeout      = 10 * time.Second
	defaultTestShortTimeout = 10 * time.Millisecond

	reqBodyC1  = "c1"
	reqBodyC2  = "c2"
	respBodyS1 = "s1"
	respBodyS2 = "s2"

	// insecureCredsTypeURL identifies the insecure channel credentials
	// plugin in a GrpcService proto (gRFC A102).
	insecureCredsTypeURL = "type.googleapis.com/envoy.extensions.grpc_service.channel_credentials.insecure.v3.InsecureCredentials"
)

func requestHeadersResponse(setHeaders map[string]string, removeHeaders []string) *v3procservicepb.ProcessingResponse {
	var setOptions []*v3corepb.HeaderValueOption
	for k, v := range setHeaders {
		setOptions = append(setOptions, &v3corepb.HeaderValueOption{
			Header: &v3corepb.HeaderValue{
				Key:   k,
				Value: v,
			},
			AppendAction: v3corepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
		})
	}
	mutation := &v3procservicepb.HeaderMutation{
		SetHeaders:    setOptions,
		RemoveHeaders: removeHeaders,
	}

	return &v3procservicepb.ProcessingResponse{
		Response: &v3procservicepb.ProcessingResponse_RequestHeaders{
			RequestHeaders: &v3procservicepb.HeadersResponse{
				Response: &v3procservicepb.CommonResponse{
					Status:         v3procservicepb.CommonResponse_CONTINUE,
					HeaderMutation: mutation,
				},
			},
		},
	}
}

func responseHeadersResponse(setHeaders map[string]string, removeHeaders []string) *v3procservicepb.ProcessingResponse {
	var setOptions []*v3corepb.HeaderValueOption
	for k, v := range setHeaders {
		setOptions = append(setOptions, &v3corepb.HeaderValueOption{
			Header: &v3corepb.HeaderValue{
				Key:   k,
				Value: v,
			},
			AppendAction: v3corepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
		})
	}
	mutation := &v3procservicepb.HeaderMutation{
		SetHeaders:    setOptions,
		RemoveHeaders: removeHeaders,
	}

	return &v3procservicepb.ProcessingResponse{
		Response: &v3procservicepb.ProcessingResponse_ResponseHeaders{
			ResponseHeaders: &v3procservicepb.HeadersResponse{
				Response: &v3procservicepb.CommonResponse{
					Status:         v3procservicepb.CommonResponse_CONTINUE,
					HeaderMutation: mutation,
				},
			},
		},
	}
}

func requestBodyResponse(body []byte) *v3procservicepb.ProcessingResponse {
	return requestBodyResponseWithEOS(body, false)
}

func requestBodyResponseWithEOS(body []byte, endOfStream bool) *v3procservicepb.ProcessingResponse {
	streamedResp := &v3procservicepb.StreamedBodyResponse{
		Body:        body,
		EndOfStream: endOfStream,
	}

	if body == nil && endOfStream {
		streamedResp.EndOfStreamWithoutMessage = true
	}

	return &v3procservicepb.ProcessingResponse{
		Response: &v3procservicepb.ProcessingResponse_RequestBody{
			RequestBody: &v3procservicepb.BodyResponse{
				Response: &v3procservicepb.CommonResponse{
					Status: v3procservicepb.CommonResponse_CONTINUE,
					BodyMutation: &v3procservicepb.BodyMutation{
						Mutation: &v3procservicepb.BodyMutation_StreamedResponse{
							StreamedResponse: streamedResp,
						},
					},
				},
			},
		},
	}
}

func responseBodyResponse(body []byte) *v3procservicepb.ProcessingResponse {
	return &v3procservicepb.ProcessingResponse{
		Response: &v3procservicepb.ProcessingResponse_ResponseBody{
			ResponseBody: &v3procservicepb.BodyResponse{
				Response: &v3procservicepb.CommonResponse{
					Status: v3procservicepb.CommonResponse_CONTINUE,
					BodyMutation: &v3procservicepb.BodyMutation{
						Mutation: &v3procservicepb.BodyMutation_StreamedResponse{
							StreamedResponse: &v3procservicepb.StreamedBodyResponse{
								Body: body,
							},
						},
					},
				},
			},
		},
	}
}

func responseTrailersResponse(setHeaders map[string]string, removeHeaders []string) *v3procservicepb.ProcessingResponse {
	var setOptions []*v3corepb.HeaderValueOption
	for k, v := range setHeaders {
		setOptions = append(setOptions, &v3corepb.HeaderValueOption{
			Header: &v3corepb.HeaderValue{
				Key:   k,
				Value: v,
			},
		})
	}
	mutation := &v3procservicepb.HeaderMutation{
		SetHeaders:    setOptions,
		RemoveHeaders: removeHeaders,
	}

	return &v3procservicepb.ProcessingResponse{
		Response: &v3procservicepb.ProcessingResponse_ResponseTrailers{
			ResponseTrailers: &v3procservicepb.TrailersResponse{
				HeaderMutation: mutation,
			},
		},
	}
}

func serverWindowUpdateResponse(downstreamDelta, upstreamDelta int64) *v3procservicepb.ProcessingResponse {
	return &v3procservicepb.ProcessingResponse{
		ServerWindowUpdate: &v3procservicepb.ProcessingResponse_ServerWindowUpdate{
			WindowIncrementDownstreamToSidestream: downstreamDelta,
			WindowIncrementUpstreamToSidestream:   upstreamDelta,
		},
	}
}

func requestBodyDrainCompleteResponse() *v3procservicepb.ProcessingResponse {
	return &v3procservicepb.ProcessingResponse{
		Response: &v3procservicepb.ProcessingResponse_RequestBody{
			RequestBody: &v3procservicepb.BodyResponse{
				Response: &v3procservicepb.CommonResponse{
					Status: v3procservicepb.CommonResponse_CONTINUE,
					BodyMutation: &v3procservicepb.BodyMutation{
						Mutation: &v3procservicepb.BodyMutation_StreamedResponse{
							StreamedResponse: &v3procservicepb.StreamedBodyResponse{
								DrainComplete: true,
							},
						},
					},
				},
			},
		},
	}
}

func responseBodyDrainCompleteResponse() *v3procservicepb.ProcessingResponse {
	return &v3procservicepb.ProcessingResponse{
		Response: &v3procservicepb.ProcessingResponse_ResponseBody{
			ResponseBody: &v3procservicepb.BodyResponse{
				Response: &v3procservicepb.CommonResponse{
					Status: v3procservicepb.CommonResponse_CONTINUE,
					BodyMutation: &v3procservicepb.BodyMutation{
						Mutation: &v3procservicepb.BodyMutation_StreamedResponse{
							StreamedResponse: &v3procservicepb.StreamedBodyResponse{
								DrainComplete: true,
							},
						},
					},
				},
			},
		},
	}
}

type testExtProcServer struct {
	v3procservicegrpc.UnimplementedExternalProcessorServer
	processFunc func(v3procservicegrpc.ExternalProcessor_ProcessServer) error
}

func (s *testExtProcServer) Process(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
	if s.processFunc != nil {
		return s.processFunc(stream)
	}
	return nil
}

// startTestExtProcessor configures extproc environment variables and function
// hooks, starts a test external processor server, and registers cleanup. It
// takes processFunc to handle Process RPC streams and returns the server's
// listener address and a function to stop the server.
func startTestExtProcessor(t *testing.T, processFunc func(v3procservicegrpc.ExternalProcessor_ProcessServer) error) (string, func()) {
	t.Helper()

	testutils.SetEnvConfig(t, &envconfig.XDSClientExtProcEnabled, true)
	internal.RegisterForTesting()
	t.Cleanup(internal.UnregisterForTesting)

	lis, err := testutils.LocalTCPListener()
	if err != nil {
		t.Fatalf("LocalTCPListener() failed: %v", err)
	}
	extprocServer := grpc.NewServer()
	testProc := &testExtProcServer{processFunc: processFunc}
	v3procservicegrpc.RegisterExternalProcessorServer(extprocServer, testProc)
	go extprocServer.Serve(lis)

	t.Cleanup(extprocServer.Stop)

	return lis.Addr().String(), extprocServer.Stop
}

// overrideDefaultFlowControlWindow overrides the default window size for the
// duration of the test and restores it upon test cleanup.
func overrideDefaultFlowControlWindow(t *testing.T, size int64) {
	t.Helper()
	orig := internal.DefaultFlowControlWindowSize
	internal.DefaultFlowControlWindowSize = size
	t.Cleanup(func() {
		internal.DefaultFlowControlWindowSize = orig
	})
}

// setupTestClient configures the management server with xDS resources that
// include the external processor filter, and creates a new gRPC client.
func setupTestClient(t *testing.T, extProcAddr string, extProcConfig *v3procfilterpb.ExternalProcessor, serverAddr string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
	t.Helper()
	managementServer, nodeID, _, xdsResolver := setup.ManagementServerAndResolver(t)
	return setupTestClientWithResolver(t, managementServer, nodeID, xdsResolver, extProcAddr, extProcConfig, serverAddr, opts...)
}

// setupTestClientWithResolver is like setupTestClient, but uses the provided
// management server and xDS resolver instead of the default trusted-server
// setup.
func setupTestClientWithResolver(t *testing.T, managementServer *e2e.ManagementServer, nodeID string, xdsResolver resolver.Builder, extProcAddr string, extProcConfig *v3procfilterpb.ExternalProcessor, serverAddr string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
	t.Helper()

	const serviceName = "test-service"

	resources := e2e.DefaultClientResources(e2e.ResourceParams{
		DialTarget: serviceName,
		NodeID:     nodeID,
		Host:       "localhost",
		Port:       testutils.ParsePort(t, serverAddr),
		SecLevel:   e2e.SecurityLevelNone,
	})
	hcm := new(v3httppb.HttpConnectionManager)
	apiListener := resources.Listeners[0].GetApiListener().GetApiListener()
	if err := apiListener.UnmarshalTo(hcm); err != nil {
		return nil, err
	}

	var timeout *durationpb.Duration
	if extProcConfig.GrpcService != nil {
		timeout = extProcConfig.GrpcService.GetTimeout()
	}
	// The GrpcService proto carries insecure channel credentials: they are
	// used when the delivering management server is trusted (the default
	// e2e bootstrap carries the trusted_xds_server feature), and are ignored
	// in favor of the bootstrap allowed_grpc_services credentials when it is
	// not.
	extProcConfig.GrpcService = &v3corepb.GrpcService{
		TargetSpecifier: &v3corepb.GrpcService_GoogleGrpc_{
			GoogleGrpc: &v3corepb.GrpcService_GoogleGrpc{
				TargetUri:                extProcAddr,
				ChannelCredentialsPlugin: []*anypb.Any{{TypeUrl: insecureCredsTypeURL}},
			},
		},
		Timeout: timeout,
	}

	hcm.HttpFilters = append([]*v3httppb.HttpFilter{e2e.HTTPFilter("extproc", extProcConfig)}, hcm.HttpFilters...)
	hcmAny := testutils.MarshalAny(t, hcm)
	resources.Listeners[0].ApiListener.ApiListener = hcmAny
	resources.Listeners[0].FilterChains[0].Filters[0].ConfigType = &v3listenerpb.Filter_TypedConfig{TypedConfig: hcmAny}

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	if err := managementServer.Update(ctx, resources); err != nil {
		return nil, err
	}

	dialOpts := append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithResolvers(xdsResolver)}, opts...)
	cc, err := grpc.NewClient("xds:///"+serviceName, dialOpts...)
	return cc, err
}

// TestAllSendUnary tests the scenario where the ExtProc filter is configured
// with all processing modes set to SEND/GRPC. Verifies that the client
// correctly routes headers and bodies to the processor, the processor returns
// instructions to apply mutations, and the client successfully completes a
// Unary RPC.
func (s) TestAllSendUnary(t *testing.T) {
	const (
		reqHeaderMutated    = "request-mutated"
		reqHeaderToRemove   = "request-to-remove"
		respHeaderMutated   = "response-mutated"
		respHeaderToRemove  = "response-to-remove"
		respTrailerMutated  = "trailer-mutated"
		respTrailerToRemove = "trailer-to-remove"
		reqBody             = "hello-request"
		reqBodyMutated      = "hello-request-mutated"
		respBody            = "hello-response"
		respBodyMutated     = "hello-response-mutated"
	)
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		for {
			req, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}

			var resp *v3procservicepb.ProcessingResponse
			switch {
			case req.GetRequestHeaders() != nil:
				// Respond to request headers to mutate them by adding "request-mutated:
				// true" and removing "request-to-remove".
				resp = requestHeadersResponse(map[string]string{reqHeaderMutated: "true"}, []string{reqHeaderToRemove})
			case req.GetRequestBody() != nil:
				// For the request body, if this is an end-of-stream message, echo EOS;
				// otherwise verify and mutate the body.
				body := req.GetRequestBody().GetBody()
				if req.GetRequestBody().GetEndOfStreamWithoutMessage() || req.GetRequestBody().GetEndOfStream() {
					resp = requestBodyResponseWithEOS(body, true)
					break
				}
				reqMsg := &testpb.SimpleRequest{}
				if err := proto.Unmarshal(body, reqMsg); err != nil {
					return fmt.Errorf("failed to unmarshal request body: %v", err)
				}
				if bodyStr := string(reqMsg.GetPayload().GetBody()); bodyStr != reqBody {
					return fmt.Errorf("unexpected request body on processor: %q, want: %q", bodyStr, reqBody)
				}
				mutatedProto := &testpb.SimpleRequest{Payload: &testpb.Payload{Body: []byte(reqBodyMutated)}}
				mutatedBytes, err := proto.Marshal(mutatedProto)
				if err != nil {
					return fmt.Errorf("failed to marshal mutated request: %v", err)
				}
				resp = requestBodyResponse(mutatedBytes)
			case req.GetResponseHeaders() != nil:
				// Respond to response headers to mutate them by adding
				// "response-mutated: true" and removing "response-to-remove".
				resp = responseHeadersResponse(map[string]string{respHeaderMutated: "true"}, []string{respHeaderToRemove})
			case req.GetResponseBody() != nil:
				// For the response body, verify the payload, and mutate the body.
				respMsg := &testpb.SimpleResponse{}
				if err := proto.Unmarshal(req.GetResponseBody().GetBody(), respMsg); err != nil {
					return fmt.Errorf("failed to unmarshal response body: %v", err)
				}
				if body := string(respMsg.GetPayload().GetBody()); body != respBody {
					return fmt.Errorf("unexpected response body on processor: %q, want: %q", body, respBody)
				}
				mutatedProto := &testpb.SimpleResponse{Payload: &testpb.Payload{Body: []byte(respBodyMutated)}}
				mutatedBytes, err := proto.Marshal(mutatedProto)
				if err != nil {
					return fmt.Errorf("failed to marshal mutated response: %v", err)
				}
				resp = responseBodyResponse(mutatedBytes)
			case req.GetResponseTrailers() != nil:
				// Respond to response trailers to mutate them by adding
				// "trailer-mutated: true" and removing "trailer-to-remove".
				resp = responseTrailersResponse(map[string]string{respTrailerMutated: "true"}, []string{respTrailerToRemove})
			}
			if err := stream.Send(resp); err != nil {
				return err
			}
		}
	})

	// Start a test stub service (backend) that verifies the mutated request
	// metadata and body from the client/filter, and sends headers, trailers,
	// and a response body back.
	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		UnaryCallF: func(ctx context.Context, in *testpb.SimpleRequest) (*testpb.SimpleResponse, error) {
			md, ok := metadata.FromIncomingContext(ctx)
			if !ok {
				return nil, fmt.Errorf("server did not receive incoming metadata")
			}
			if vals := md.Get(reqHeaderMutated); len(vals) == 0 || vals[0] != "true" {
				return nil, fmt.Errorf("missing or invalid request-mutated header: %v", vals)
			}
			if vals := md.Get(reqHeaderToRemove); len(vals) > 0 {
				return nil, fmt.Errorf("request-to-remove header was not removed: %v", vals)
			}
			if body := string(in.GetPayload().GetBody()); body != reqBodyMutated {
				return nil, fmt.Errorf("unexpected request body: %q, want: %q", body, reqBodyMutated)
			}

			if err := grpc.SendHeader(ctx, metadata.Pairs(respHeaderToRemove, "true")); err != nil {
				return nil, err
			}
			if err := grpc.SetTrailer(ctx, metadata.Pairs(respTrailerToRemove, "true")); err != nil {
				return nil, err
			}

			return &testpb.SimpleResponse{Payload: &testpb.Payload{Body: []byte(respBody)}}, nil
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)

	// Send a Unary RPC from the client with "hello-request" and header
	// "request-to-remove", and verify that the final received response body is
	// "hello-response-mutated".
	reqMsg := &testpb.SimpleRequest{Payload: &testpb.Payload{Body: []byte(reqBody)}}
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs(reqHeaderToRemove, "true"))

	resp, err := client.UnaryCall(ctx, reqMsg)
	if err != nil {
		t.Fatalf("UnaryCall() failed: %v", err)
	}
	if body := string(resp.GetPayload().GetBody()); body != respBodyMutated {
		t.Fatalf("UnaryCall() returned payload: %s, want: %s", body, respBodyMutated)
	}
}

// TestStreamingModifications tests the scenario where the ExtProc filter is
// configured with SEND/GRPC processing modes for a bidirectional streaming RPC.
// Verifies that the client correctly routes headers and bodies to the
// processor, the server receives the mutated requests, and the client receives
// the correctly mutated responses back, even when the processor changes the
// response count.
func (s) TestStreamingModifications(t *testing.T) {
	const (
		reqHeaderModified   = "req-header-modified"
		respHeaderModified  = "resp-header-modified"
		respTrailerModified = "resp-trailer-modified"
		reqBodyC3           = "c3"
		reqBodyC4           = "c4"
	)
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		for {
			req, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}

			var resps []*v3procservicepb.ProcessingResponse
			switch {
			case req.GetRequestHeaders() != nil:
				// Return a response instructing the filter to mutate request headers by
				// adding "req-header-modified: true".
				resps = append(resps, requestHeadersResponse(map[string]string{reqHeaderModified: "true"}, nil))
			case req.GetRequestBody() != nil:
				body := req.GetRequestBody()
				// For the request body, if this is an end-of-stream message, echo EOS;
				// otherwise mutate the request body by adding `_req_body_modified` to
				// the body.
				if body.GetEndOfStreamWithoutMessage() || body.GetEndOfStream() {
					resps = append(resps, requestBodyResponseWithEOS(body.GetBody(), true))
				} else {
					reqMsg := &testpb.StreamingOutputCallRequest{}
					if err := proto.Unmarshal(body.GetBody(), reqMsg); err != nil {
						return err
					}
					reqMsg.Payload.Body = append(reqMsg.Payload.Body, []byte("_req_body_modified")...)
					mutated, err := proto.Marshal(reqMsg)
					if err != nil {
						return err
					}
					resps = append(resps, requestBodyResponse(mutated))
				}
			case req.GetResponseHeaders() != nil:
				// Return a response instructing the filter to mutate response headers
				// by adding "resp-header-modified: true".
				resps = append(resps, responseHeadersResponse(map[string]string{respHeaderModified: "true"}, nil))
			case req.GetResponseBody() != nil:
				// For the response body, return 2 body responses, each with a different
				// appended string, to simulate the server sending 2 messages for the
				// client's 1 message.
				body := req.GetResponseBody()
				respMsg := &testpb.StreamingOutputCallResponse{}
				if err := proto.Unmarshal(body.GetBody(), respMsg); err != nil {
					return err
				}
				origBody := respMsg.Payload.Body
				// Send 2 messages for 1 server message received.
				respMsg.Payload.Body = append(origBody, []byte("_resp_body_modified_1")...)
				mutated1, err := proto.Marshal(respMsg)
				if err != nil {
					return err
				}
				resps = append(resps, responseBodyResponse(mutated1))

				respMsg.Payload.Body = append(origBody, []byte("_resp_body_modified_2")...)
				mutated2, err := proto.Marshal(respMsg)
				if err != nil {
					return err
				}
				resps = append(resps, responseBodyResponse(mutated2))
			case req.GetResponseTrailers() != nil:
				// Return a response instructing the filter to mutate response trailers
				// by adding "resp-trailer-modified: true".
				resps = append(resps, responseTrailersResponse(map[string]string{respTrailerModified: "true"}, nil))
			}
			for _, r := range resps {
				if err := stream.Send(r); err != nil {
					return err
				}
			}
		}
	})

	// Start a test stub service.
	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			// Verify if the data plane server receives the mutated headers.
			md, ok := metadata.FromIncomingContext(stream.Context())
			if !ok {
				return fmt.Errorf("server did not receive incoming metadata")
			}
			hdr := md.Get(reqHeaderModified)
			if len(hdr) != 1 || hdr[0] != "true" {
				return fmt.Errorf("missing or invalid req-header-modified: %v", hdr)
			}

			// Explicitly send response headers to client.
			if err := stream.SendHeader(metadata.Pairs("resp-header-from-server", "present")); err != nil {
				return err
			}

			var msgCount int
			for {
				in, err := stream.Recv()
				// Check the message count once we receive io.EOF.
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
				msgCount++
				wantBody := fmt.Sprintf("c%d_req_body_modified", msgCount)
				if string(in.GetPayload().GetBody()) != wantBody {
					return fmt.Errorf("server received unexpected message body: %s, want: %s", string(in.GetPayload().GetBody()), wantBody)
				}
				// Send one response message for each client request.
				if err := stream.Send(&testpb.StreamingOutputCallResponse{
					Payload: &testpb.Payload{Body: append(in.GetPayload().GetBody(), []byte("_s1")...)},
				}); err != nil {
					return err
				}
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)

	// Make the Streaming call and verify it succeeds and correctly returns the
	// modified payloads.
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	messages := [][]byte{
		[]byte(reqBodyC1),
		[]byte(reqBodyC2),
		[]byte(reqBodyC3),
		[]byte(reqBodyC4),
	}

	for _, msg := range messages {
		reqMsg := &testpb.StreamingOutputCallRequest{
			Payload: &testpb.Payload{
				Body: msg,
			},
		}
		if err := stream.Send(reqMsg); err != nil {
			t.Fatalf("stream.Send(%s) failed: %v", string(msg), err)
		}

		// Verify we receive exactly 2 messages for each client request because the
		// processor server responds with 2 messages for every server message.
		for i := 1; i <= 2; i++ {
			resp, err := stream.Recv()
			if err != nil {
				t.Fatalf("stream.Recv() failed: %v", err)
			}
			wantBody := fmt.Sprintf("%s_req_body_modified_s1_resp_body_modified_%d", string(msg), i)
			if string(resp.GetPayload().GetBody()) != wantBody {
				t.Fatalf("stream.Recv() returned payload: %s, want: %s", resp.GetPayload().GetBody(), wantBody)
			}
		}
	}

	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}

	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() returned error: %v, want EOF", err)
	}

	// Verify mutated response headers, even though Header() is called after
	// Recv().
	headerMetadata, err := stream.Header()
	if err != nil {
		t.Fatalf("stream.Header() failed: %v", err)
	}
	gotHdr := headerMetadata.Get(respHeaderModified)
	if len(gotHdr) != 1 || gotHdr[0] != "true" {
		t.Fatalf("Client received mutated-resp-header = %v, want [true]", gotHdr)
	}

	// Verify mutated response trailers..
	trailerMetadata := stream.Trailer()
	gotTrailers := trailerMetadata.Get(respTrailerModified)
	if len(gotTrailers) != 1 || gotTrailers[0] != "true" {
		t.Fatalf("Client received resp-trailer-modified = %v, want [true]", gotTrailers)
	}
}

// TestProtocolConfigInFirstMessage tests the scenario where multiple processing
// requests are sent over an active stream. Verifies that the first
// ProcessingRequest sent to the processor server contains a valid
// ProtocolConfig populated with the current ProcessingMode, and subsequent
// requests do not.
func (s) TestProtocolConfigInFirstMessage(t *testing.T) {
	var receivedCall atomic.Bool
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		for {
			req, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}

			// For the first message, verify that the protocol config is present and
			// matches the configured processing modes.
			if receivedCall.CompareAndSwap(false, true) {
				pConfig := req.GetProtocolConfig()
				if pConfig == nil {
					return fmt.Errorf("proc server got nil in first request, want ProtocolConfig")
				}
				wantConfig := &v3procservicepb.ProtocolConfiguration{
					RequestBodyMode:  v3procfilterpb.ProcessingMode_GRPC,
					ResponseBodyMode: v3procfilterpb.ProcessingMode_NONE,
				}
				if !proto.Equal(pConfig, wantConfig) {
					return fmt.Errorf("proc server got protocol config %v, want %v", pConfig, wantConfig)
				}
			} else {
				// For all subsequent messages, verify that the protocol config is not
				// populated.
				if req.GetProtocolConfig() != nil {
					return fmt.Errorf("subsequent request unexpectedly had ProtocolConfig populated")
				}
			}

			var resp *v3procservicepb.ProcessingResponse
			switch {
			case req.GetRequestHeaders() != nil:
				// Send a response for request header with no mutations.
				resp = requestHeadersResponse(nil, nil)
			case req.GetRequestBody() != nil:
				body := req.GetRequestBody()
				if body.GetEndOfStreamWithoutMessage() || body.GetEndOfStream() {
					resp = requestBodyResponseWithEOS(body.GetBody(), true)
					break
				}
				// Echo the request body back as is.
				resp = requestBodyResponse(body.GetBody())
			case req.GetResponseHeaders() != nil:
				// Send a response for response header with no mutations.
				resp = responseHeadersResponse(nil, nil)
			case req.GetResponseBody() != nil:
				return fmt.Errorf("unexpectedly received ResponseBody in proc server because response body mode was set to skip")
			case req.GetResponseTrailers() != nil:
				// Send a response for response trailers with no mutations.
				resp = responseTrailersResponse(nil, nil)
			}
			if err := stream.Send(resp); err != nil {
				return err
			}
		}
	})

	// Backend stub service echoes request payload.
	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		UnaryCallF: func(_ context.Context, in *testpb.SimpleRequest) (*testpb.SimpleResponse, error) {
			return &testpb.SimpleResponse{Payload: in.GetPayload()}, nil
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_NONE,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	// Send UnaryCall and verify processor received at least one request.
	reqMsg := &testpb.SimpleRequest{Payload: &testpb.Payload{Body: []byte("hello-extproc")}}
	if _, err := client.UnaryCall(ctx, reqMsg); err != nil {
		t.Fatalf("UnaryCall() failed: %v", err)
	}

	if !receivedCall.Load() {
		t.Fatal("No requests received by the mock processor")
	}
}

// TestWaitForDataplane tests the scenario where an outbound RPC is initiated
// before the external processor confirms header mutations. Verifies that
// outbound events do not reach the backend until the processor responds to the
// request headers.
func (s) TestWaitForDataplane(t *testing.T) {
	unblockHeaders := make(chan struct{})

	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		for {
			req, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}

			var resp *v3procservicepb.ProcessingResponse
			switch {
			case req.GetRequestHeaders() != nil:
				<-unblockHeaders
				resp = requestHeadersResponse(nil, nil)
			case req.GetRequestBody() != nil:
				// For the request body, echo the payload back while preserving the
				// end-of-stream flag.
				body := req.GetRequestBody()
				if body.GetEndOfStreamWithoutMessage() || body.GetEndOfStream() {
					resp = requestBodyResponseWithEOS(body.GetBody(), body.EndOfStream)
				} else {
					resp = requestBodyResponse(body.GetBody())
				}
			default:
				resp = &v3procservicepb.ProcessingResponse{}
			}
			if err := stream.Send(resp); err != nil {
				return err
			}
		}
	})

	backendCalledCh := make(chan struct{})
	var backendMessagesReceived int32
	backendCloseSendReceived := make(chan struct{})

	// Backend stub records when handler is invoked and counts received messages.
	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			close(backendCalledCh)
			for {
				_, err := stream.Recv()
				if err == io.EOF {
					close(backendCloseSendReceived)
					return nil
				}
				if err != nil {
					return err
				}
				atomic.AddInt32(&backendMessagesReceived, 1)
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode: v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:   v3procfilterpb.ProcessingMode_GRPC,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)

	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send message and call CloseSend. Since header response is blocked,
	// these should not reach the backend.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte("msg")}}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend failed: %v", err)
	}

	// Verify backend does not receive any calls or messages.
	select {
	case <-backendCalledCh:
		t.Fatal("Backend was called prematurely before headers were processed")
	case <-time.After(defaultTestShortTimeout):
	}

	// Unblock the processor's headers response.
	close(unblockHeaders)

	// Verify backend eventually receives everything.
	select {
	case <-backendCalledCh:
	case <-ctx.Done():
		t.Fatal("Timeout waiting for backend to be called")
	}

	select {
	case <-backendCloseSendReceived:
	case <-ctx.Done():
		t.Fatal("Timeout waiting for backend to receive CloseSend")
	}

	if got := atomic.LoadInt32(&backendMessagesReceived); got != 1 {
		t.Fatalf("Backend received %d messages, want 1", got)
	}
}

// TestTrailersOnly tests the scenario where the backend sends an immediate
// Trailers-Only response. Verifies that this is correctly delivered to the
// processor as a ResponseHeader message with end_of_stream set to true.
func (s) TestTrailersOnly(t *testing.T) {
	const respHeaderModified = "resp-header-modified"

	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		req, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}

		if req.GetResponseHeaders() == nil {
			return fmt.Errorf("proc server got %v, want ResponseHeaders message", req)
		}
		// When the trailers-only response headers arrive, verify that
		// end-of-stream is set to true and return a response instructing the
		// filter to add "resp-header-modified: true".
		respHeaders := req.GetResponseHeaders()
		if !respHeaders.GetEndOfStream() {
			return fmt.Errorf("proc server got EndOfStream=false, want true for Trailers-Only response headers")
		}
		resp := responseHeadersResponse(map[string]string{respHeaderModified: "true"}, nil)
		return stream.Send(resp)
	})
	// Backend stub service immediately returns an Aborted error to trigger
	// Trailers-Only.
	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			// Wait for client request message before failing.
			if _, err := stream.Recv(); err != nil {
				return err
			}
			// Return abort error immediately to trigger Trailers-Only.
			return status.Error(codes.Aborted, "intentional backend failure")
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			ResponseHeaderMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send request message c1 to trigger the server handler.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}

	// Recv should return Aborted (trailers-only)
	_, err = stream.Recv()
	if status.Code(err) != codes.Aborted {
		t.Fatalf("stream.Recv() returned error: %v, want Aborted", err)
	}

	// Verify that calling Header() on a trailers-only stream returns nil, nil to
	// be consistent with non-extproc streams.
	headerMetadata, err := stream.Header()
	if err != nil || headerMetadata != nil {
		t.Fatalf("stream.Header() = (%v, %v), want (nil, nil)", headerMetadata, err)
	}

	// Verify mutated response trailers.
	trailerMetadata := stream.Trailer()
	gotTrailers := trailerMetadata.Get(respHeaderModified)
	if len(gotTrailers) != 1 || gotTrailers[0] != "true" {
		t.Fatalf("Client received resp-header-modified = %v, want [true]", gotTrailers)
	}
}

// TestHeaderAfterContextCancel tests the scenario where the RPC context is
// canceled after Recv() returns a message and Header() is called afterwards.
// Verifies that Header() returns the already processed response headers
// instead of a context error.
func (s) TestHeaderAfterContextCancel(t *testing.T) {
	const respHeaderModified = "resp-header-modified"

	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		for {
			req, err := stream.Recv()
			if err != nil {
				return err
			}
			var resp *v3procservicepb.ProcessingResponse
			switch {
			case req.GetResponseHeaders() != nil:
				// Return a response instructing the filter to add
				// "resp-header-modified: true".
				resp = responseHeadersResponse(map[string]string{respHeaderModified: "true"}, nil)
			case req.GetResponseBody() != nil:
				// Echo the response body back as is.
				resp = responseBodyResponse(req.GetResponseBody().GetBody())
			default:
				return fmt.Errorf("proc server got unexpected request %v", req)
			}
			if err := stream.Send(resp); err != nil {
				return err
			}
		}
	})
	// Backend stub service sends a single response message and keeps the stream
	// open until the client cancels the RPC.
	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			if err := stream.Send(&testpb.StreamingOutputCallResponse{}); err != nil {
				return err
			}
			<-stream.Context().Done()
			return nil
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SKIP,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("stream.Recv() failed: %v", err)
	}

	// Cancel the RPC context after the response headers have been processed.
	cancel()

	headerMetadata, err := stream.Header()
	if err != nil {
		t.Fatalf("stream.Header() failed: %v", err)
	}
	if got := headerMetadata.Get(respHeaderModified); len(got) != 1 || got[0] != "true" {
		t.Fatalf("Client received resp-header-modified = %v, want [true]", got)
	}
}

// TestHeaderAfterContextCancelTrailersOnly tests the scenario where the backend
// sends a Trailers-Only response and the RPC context is canceled after Recv()
// returns, before Header() is called. Verifies that Header() returns (nil, nil)
// instead of a context error.
func (s) TestHeaderAfterContextCancelTrailersOnly(t *testing.T) {
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseHeaders() == nil {
			return fmt.Errorf("proc server got %v, want ResponseHeaders message", req)
		}
		return stream.Send(responseHeadersResponse(nil, nil))
	})
	// Backend stub service immediately returns an Aborted error to trigger
	// Trailers-Only.
	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(testgrpc.TestService_FullDuplexCallServer) error {
			return status.Error(codes.Aborted, "intentional backend failure")
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			ResponseHeaderMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}
	if _, err := stream.Recv(); status.Code(err) != codes.Aborted {
		t.Fatalf("stream.Recv() returned error: %v, want Aborted", err)
	}

	// Cancel the RPC context after the trailers-only response has been
	// processed.
	cancel()

	// Verify that stream.Header() returns (nil, nil) for a trailers-only
	// response.
	if headerMetadata, err := stream.Header(); err != nil || headerMetadata != nil {
		t.Fatalf("stream.Header() = (%v, %v), want (nil, nil)", headerMetadata, err)
	}

	// Verify response trailers were received from backend.
	if trailerMetadata := stream.Trailer(); trailerMetadata == nil {
		t.Fatalf("stream.Trailer() = nil, want metadata")
	}
}

// TestImmediateResponse tests filter behavior on receiving an ImmediateResponse
// under different configurations.
func (s) TestImmediateResponse(t *testing.T) {
	const simulatedImmediateResp = "simulated immediate response"
	tests := []struct {
		name                     string
		disableImmediateResponse bool
		failureModeAllow         bool
		grpcStatus               *v3procservicepb.GrpcStatus
		wantCode                 codes.Code
		wantMsgContains          string
	}{
		{
			name:                     "Enabled",
			disableImmediateResponse: false,
			failureModeAllow:         false,
			grpcStatus:               &v3procservicepb.GrpcStatus{Status: uint32(codes.Aborted)},
			wantCode:                 codes.Aborted,
			wantMsgContains:          simulatedImmediateResp,
		},
		{
			name:                     "EnabledWithFailureModeAllow",
			disableImmediateResponse: false,
			failureModeAllow:         true,
			grpcStatus:               &v3procservicepb.GrpcStatus{Status: uint32(codes.Aborted)},
			wantCode:                 codes.Aborted,
			wantMsgContains:          simulatedImmediateResp,
		},
		{
			name:                     "Disabled",
			disableImmediateResponse: true,
			failureModeAllow:         false,
			grpcStatus:               &v3procservicepb.GrpcStatus{Status: uint32(codes.Aborted)},
			wantCode:                 codes.Internal,
			wantMsgContains:          "external processor sent an immediate response but immediate responses are disabled in configuration",
		},
		{
			name:                     "DisabledWithFailureModeAllow",
			disableImmediateResponse: true,
			failureModeAllow:         true,
			grpcStatus:               &v3procservicepb.GrpcStatus{Status: uint32(codes.Aborted)},
			wantCode:                 codes.OK,
		},
		{
			// Per gRFC A93, UNKNOWN is used if grpc_status is unset.
			name:            "StatusUnset",
			wantCode:        codes.Unknown,
			wantMsgContains: simulatedImmediateResp,
		},
		{
			name:            "StatusOutOfRange",
			grpcStatus:      &v3procservicepb.GrpcStatus{Status: 17},
			wantCode:        codes.Unknown,
			wantMsgContains: simulatedImmediateResp,
		},
		{
			// An RPC cannot succeed before the server trailers are received.
			name:            "StatusOK",
			grpcStatus:      &v3procservicepb.GrpcStatus{Status: uint32(codes.OK)},
			wantCode:        codes.Internal,
			wantMsgContains: simulatedImmediateResp,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				req, err := stream.Recv()
				if err != nil {
					return err
				}
				if req.GetRequestHeaders() == nil {
					return fmt.Errorf("proc server got %v, want request headers", req)
				}
				// When the request headers arrive, respond immediately with the
				// configured status and simulated details.
				resp := &v3procservicepb.ProcessingResponse{
					Response: &v3procservicepb.ProcessingResponse_ImmediateResponse{
						ImmediateResponse: &v3procservicepb.ImmediateResponse{
							GrpcStatus: tc.grpcStatus,
							Details:    simulatedImmediateResp,
						},
					},
				}
				return stream.Send(resp)
			})

			stub := stubserver.StartTestService(t, nil)
			defer stub.Stop()

			cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
				ProcessingMode: &v3procfilterpb.ProcessingMode{
					RequestHeaderMode: v3procfilterpb.ProcessingMode_SEND,
				},
				DisableImmediateResponse: tc.disableImmediateResponse,
				FailureModeAllow:         tc.failureModeAllow,
			}, stub.Address)
			if err != nil {
				t.Fatalf("Failed to dial: %v", err)
			}
			defer cc.Close()
			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			client := testgrpc.NewTestServiceClient(cc)
			_, err = client.EmptyCall(ctx, &testpb.Empty{})
			if tc.wantCode == codes.OK {
				if err != nil {
					t.Fatalf("EmptyCall() failed unexpectedly %v", err)
				}
				return
			}

			if got := status.Code(err); got != tc.wantCode {
				t.Fatalf("EmptyCall() returned status code %v, want %v", got, tc.wantCode)
			}
			if tc.wantMsgContains != "" && !strings.Contains(err.Error(), tc.wantMsgContains) {
				t.Fatalf("EmptyCall() returned error message %q, want it to contain %q", err.Error(), tc.wantMsgContains)
			}
		})
	}
}

// TestStreamFailureHeaderPhaseDeny verifies that if the external processor
// stream fails during the request header phase due to different conditions and
// failure_mode_allow is false, the RPC fails with correct errors.
func (s) TestStreamFailureHeaderPhaseDeny(t *testing.T) {
	tests := []struct {
		name            string
		processFunc     func(v3procservicegrpc.ExternalProcessor_ProcessServer) error
		wantMsgContains string
	}{
		{
			name: "AbruptStreamFailure",
			processFunc: func(v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				return status.Error(codes.Unavailable, "abrupt stream failure")
			},
			wantMsgContains: "abrupt stream failure",
		},
		{
			name: "UnexpectedHeaderStatus",
			processFunc: func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				req, err := stream.Recv()
				if err != nil {
					return err
				}
				if req.GetRequestHeaders() == nil {
					return fmt.Errorf("proc server got %v, want request headers", req)
				}
				// When the request headers arrive, respond with an invalid status of
				// continue and replace.
				resp := &v3procservicepb.ProcessingResponse{
					Response: &v3procservicepb.ProcessingResponse_RequestHeaders{
						RequestHeaders: &v3procservicepb.HeadersResponse{
							Response: &v3procservicepb.CommonResponse{
								Status: v3procservicepb.CommonResponse_CONTINUE_AND_REPLACE,
							},
						},
					},
				}
				return stream.Send(resp)
			},
			wantMsgContains: "external processor returned unexpected status CONTINUE_AND_REPLACE for request headers, expected CONTINUE",
		},
		{
			name: "UnexpectedCompressedBodyMessage",
			processFunc: func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				req, err := stream.Recv()
				if err != nil {
					return err
				}
				if req.GetRequestHeaders() == nil {
					return fmt.Errorf("proc server got %v, want request headers", req)
				}
				// When the request headers arrive, respond with an unexpected request
				// body message having the compressed flag set.
				resp := &v3procservicepb.ProcessingResponse{
					Response: &v3procservicepb.ProcessingResponse_RequestBody{
						RequestBody: &v3procservicepb.BodyResponse{
							Response: &v3procservicepb.CommonResponse{
								Status: v3procservicepb.CommonResponse_CONTINUE,
								BodyMutation: &v3procservicepb.BodyMutation{
									Mutation: &v3procservicepb.BodyMutation_StreamedResponse{
										StreamedResponse: &v3procservicepb.StreamedBodyResponse{
											GrpcMessageCompressed: true,
										},
									},
								},
							},
						},
					},
				}
				return stream.Send(resp)
			},
			wantMsgContains: "external processor returned an unexpected message type *ext_procv3.ProcessingResponse_RequestBody, expected request headers response",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lisAddr, _ := startTestExtProcessor(t, tc.processFunc)

			stub := stubserver.StartTestService(t, nil)
			defer stub.Stop()

			cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
				ProcessingMode: &v3procfilterpb.ProcessingMode{
					RequestHeaderMode: v3procfilterpb.ProcessingMode_SEND,
				},
				FailureModeAllow: false,
			}, stub.Address)
			if err != nil {
				t.Fatalf("Failed to dial: %v", err)
			}
			defer cc.Close()
			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			client := testgrpc.NewTestServiceClient(cc)
			// Verify EmptyCall fails with status Internal and expected error message.
			_, err = client.EmptyCall(ctx, &testpb.Empty{})
			if got, want := status.Code(err), codes.Internal; got != want {
				t.Fatalf("EmptyCall() returned status code %v, want %v", got, want)
			}
			if tc.wantMsgContains != "" && !strings.Contains(err.Error(), tc.wantMsgContains) {
				t.Fatalf("EmptyCall() returned error message %q, want it to contain %q", err.Error(), tc.wantMsgContains)
			}
		})
	}
}

// TestStreamFailureHeaderPhaseAllow verifies that if the external processor
// stream fails during the request header phase and failure_mode_allow is true,
// the filter is bypassed and the RPC succeeds.
func (s) TestStreamFailureHeaderPhaseAllow(t *testing.T) {
	tests := []struct {
		name        string
		processFunc func(v3procservicegrpc.ExternalProcessor_ProcessServer) error
	}{
		{
			name: "AbruptStreamFailure",
			processFunc: func(v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				return status.Error(codes.Unavailable, "abrupt stream failure")
			},
		},
		{
			name: "GracefulStreamClosure",
			processFunc: func(v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				// Immediately close processor stream with io.EOF without replying.
				return nil
			},
		},
		{
			name: "UnexpectedHeaderStatus",
			processFunc: func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				req, err := stream.Recv()
				if err != nil {
					return err
				}
				if req.GetRequestHeaders() == nil {
					return fmt.Errorf("proc server got %v, want request headers", req)
				}
				// When the request headers arrive, respond with an invalid status of
				// continue and replace.
				resp := &v3procservicepb.ProcessingResponse{
					Response: &v3procservicepb.ProcessingResponse_RequestHeaders{
						RequestHeaders: &v3procservicepb.HeadersResponse{
							Response: &v3procservicepb.CommonResponse{
								Status: v3procservicepb.CommonResponse_CONTINUE_AND_REPLACE,
							},
						},
					},
				}
				return stream.Send(resp)
			},
		},
		{
			name: "UnexpectedCompressedBodyMessage",
			processFunc: func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				req, err := stream.Recv()
				if err != nil {
					return err
				}
				if req.GetRequestHeaders() == nil {
					return fmt.Errorf("proc server got %v, want request headers", req)
				}
				// When the request headers arrive, respond with an unexpected request
				// body message having the compressed flag set.
				resp := &v3procservicepb.ProcessingResponse{
					Response: &v3procservicepb.ProcessingResponse_RequestBody{
						RequestBody: &v3procservicepb.BodyResponse{
							Response: &v3procservicepb.CommonResponse{
								Status: v3procservicepb.CommonResponse_CONTINUE,
								BodyMutation: &v3procservicepb.BodyMutation{
									Mutation: &v3procservicepb.BodyMutation_StreamedResponse{
										StreamedResponse: &v3procservicepb.StreamedBodyResponse{
											GrpcMessageCompressed: true,
										},
									},
								},
							},
						},
					},
				}
				return stream.Send(resp)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lisAddr, _ := startTestExtProcessor(t, tc.processFunc)

			stub := stubserver.StartTestService(t, nil)
			defer stub.Stop()

			cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
				ProcessingMode: &v3procfilterpb.ProcessingMode{
					RequestHeaderMode: v3procfilterpb.ProcessingMode_SEND,
				},
				FailureModeAllow: true,
			}, stub.Address)
			if err != nil {
				t.Fatalf("Failed to dial: %v", err)
			}
			defer cc.Close()
			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			client := testgrpc.NewTestServiceClient(cc)
			// Verify EmptyCall succeeds when failure_mode_allow is true.
			if _, err = client.EmptyCall(ctx, &testpb.Empty{}); err != nil {
				t.Fatalf("EmptyCall() failed unexpectedly when failure_mode_allow is true: %v", err)
			}
		})
	}
}

// TestGracefulStreamClosureDeny verifies that when the external processor
// stream ends gracefully during the request header phase while
// failure_mode_allow is false, the filter unblocks via bypass and the RPC
// cleanly continues and succeeds.
func (s) TestGracefulStreamClosureDeny(t *testing.T) {
	lisAddr, _ := startTestExtProcessor(t, func(v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Immediately close the processor stream completely gracefully without
		// replying. Verifies that when the client receives io.EOF right during
		// initial header processing, bypass is triggered and the client RPC
		// continues regardless of failure_mode_allow.
		return nil
	})

	stub := stubserver.StartTestService(t, nil)
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode: v3procfilterpb.ProcessingMode_SEND,
		},
		FailureModeAllow: false,
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	// Verify that even with failure_mode_allow: false, graceful stream closure
	// allows EmptyCall to succeed.
	if _, err := client.EmptyCall(ctx, &testpb.Empty{}); err != nil {
		t.Fatalf("EmptyCall() failed with error %v right when failure_mode_allow is false after graceful stream closure, expected clean continuation", err)
	}
}

// TestStreamFailureBodyPhaseAllow tests the scenario where the external
// processor stream fails abruptly during the request body phase while
// failure_mode_allow is true. Verifies that the RPC fails since
// failure_mode_allow is not respected once body has been sent to the external
// processor.
func (s) TestStreamFailureBodyPhaseAllow(t *testing.T) {
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive request headers and respond with no mutations.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("proc server got %v, want request headers", req)
		}
		resp := requestHeadersResponse(nil, nil)
		if err := stream.Send(resp); err != nil {
			return err
		}

		// Receive request message and echo back.
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		bodyBytes := req.GetRequestBody().GetBody()
		reqMsg := new(testpb.StreamingOutputCallRequest)
		if err := proto.Unmarshal(bodyBytes, reqMsg); err != nil {
			return fmt.Errorf("failed to unmarshal request body: %v", err)
		}
		if got, want := string(reqMsg.GetPayload().GetBody()), reqBodyC1; got != want {
			return fmt.Errorf("got body %q, want %q", got, want)
		}
		resp = requestBodyResponse(bodyBytes)
		if err := stream.Send(resp); err != nil {
			return err
		}
		// Immediately after replying to body "c1", fail abruptly with Unavailable
		// error.
		return status.Error(codes.Unavailable, "abrupt stream failure in body phase")
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			// Receive c1.
			in1, err := stream.Recv()
			if err != nil {
				return err
			}
			if got, want := string(in1.GetPayload().GetBody()), reqBodyC1; got != want {
				return status.Errorf(codes.FailedPrecondition, "got body %q, want %q", got, want)
			}

			// Send s1.
			if err := stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: []byte(respBodyS1)},
			}); err != nil {
				return err
			}

			// Try to receive c2 but we should get error as ext_proc stream failed
			// after body messages started, overriding failure_mode_allow=true.
			if _, err = stream.Recv(); err == nil {
				return fmt.Errorf("unexpectedly received client messages when expected rpc to fail")
			}
			return nil
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
		FailureModeAllow: true,
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send c1.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
		t.Fatalf("stream.Send(c1) failed: %v", err)
	}

	// Subsequent Recv/Send must fail with INTERNAL status because ext_proc stream
	// failed after body messages started, overriding failure_mode_allow=true.
	_, err = stream.Recv()
	if got, want := status.Code(err), codes.Internal; got != want {
		t.Fatalf("stream.Recv() returned status code %v, want %v", got, want)
	}
}

// TestStreamFailureBodyModeNoneAllow tests the scenario where the external
// processor stream fails abruptly after initial headers while BodySendMode is
// NONE and failure_mode_allow is true. Verifies that because no body messages
// were sent to ext_proc, the data plane RPC is allowed to continue unharmed.
func (s) TestStreamFailureBodyModeNoneAllow(t *testing.T) {
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive request headers and respond with no mutations.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("proc server got %v, want request headers", req)
		}
		resp := requestHeadersResponse(nil, nil)
		if err := stream.Send(resp); err != nil {
			return err
		}
		// Immediately fail abruptly with Unavailable error after sending header
		// response.
		return status.Error(codes.Unavailable, "abrupt stream failure after headers")
	})

	// Backend stub simply echoes payload it receives.
	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			for {
				req, err := stream.Recv()
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
				if err := stream.Send(&testpb.StreamingOutputCallResponse{
					Payload: req.GetPayload(),
				}); err != nil {
					return err
				}
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode: v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:   v3procfilterpb.ProcessingMode_NONE,
			ResponseBodyMode:  v3procfilterpb.ProcessingMode_NONE,
		},
		FailureModeAllow: true,
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send c1.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
		t.Fatalf("stream.Send(c1) failed: %v", err)
	}

	// Receive echo of c1.
	resp1, err := stream.Recv()
	if err != nil {
		t.Fatalf("stream.Recv(c1) failed: %v", err)
	}
	if got, want := string(resp1.GetPayload().GetBody()), reqBodyC1; got != want {
		t.Fatalf("Got response %q, want %q", got, want)
	}

	// Send c2.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC2)}}); err != nil {
		t.Fatalf("stream.Send(c2) failed: %v", err)
	}

	// Receive echo of c2.
	resp2, err := stream.Recv()
	if err != nil {
		t.Fatalf("stream.Recv(c2) failed: %v", err)
	}
	if got, want := string(resp2.GetPayload().GetBody()), reqBodyC2; got != want {
		t.Fatalf("Got response %q, want %q", got, want)
	}

	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}

	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() returned error: %v, want io.EOF", err)
	}
}

// TestStreamFailureTrailerPhaseAllow tests the scenario where the external
// processor stream fails abruptly during the response trailer phase while
// failure_mode_allow is true and body mode are not send. Verifies that calling
// Trailer() does not hang and instead returns the unmutated trailers directly
// from the data plane stream.
func (s) TestStreamFailureTrailerPhaseAllow(t *testing.T) {
	const (
		testTrailerKey = "test-trailer"
		originalVal    = "original"
	)
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive request headers and respond with no mutations.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("proc server got %v, want request headers", req)
		}
		resp := requestHeadersResponse(nil, nil)
		if err := stream.Send(resp); err != nil {
			return err
		}

		// When the response trailers request arrives, fail abruptly by returning an
		// unavailable error.
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseTrailers() == nil {
			return fmt.Errorf("proc server got %v, want response trailers", req)
		}
		return status.Error(codes.Unavailable, "abrupt stream failure in trailer phase")
	})

	// Backend stub sets trailer "test-trailer: original" and echoes payload.
	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			in, err := stream.Recv()
			if err != nil {
				return err
			}
			stream.SetTrailer(metadata.Pairs(testTrailerKey, originalVal))
			return stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: in.GetPayload(),
			})
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_NONE,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_NONE,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
		FailureModeAllow: true,
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
		t.Fatalf("stream.Send(c1) failed: %v", err)
	}

	resp, err := stream.Recv()
	if err != nil {
		t.Fatalf("stream.Recv(c1) failed: %v", err)
	}
	if got, want := string(resp.GetPayload().GetBody()), reqBodyC1; got != want {
		t.Fatalf("Got response %q, want %q", got, want)
	}

	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}

	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() returned error: %v, want io.EOF", err)
	}

	// Calling Trailer() should not hang and must return the unmutated trailer.
	got := stream.Trailer()
	if vals := got.Get(testTrailerKey); len(vals) != 1 || vals[0] != originalVal {
		t.Fatalf("Trailer() returned %v, want test-trailer containing 'original'", got)
	}
}

// TestStreamFailureResponseHeaderPhaseAllow tests the scenario where the
// external processor stream fails abruptly during the response header phase
// while failure_mode_allow is true. Verifies that calling Header() does not
// hang and instead returns the unmutated response headers amd messages from the
// data plane stream.
func (s) TestStreamFailureResponseHeaderPhaseAllow(t *testing.T) {
	const (
		testHeaderKey = "test-header"
		originalVal   = "original"
	)
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive request headers and respond with no mutations.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("proc server got %v, want request headers", req)
		}
		resp := requestHeadersResponse(nil, nil)
		if err := stream.Send(resp); err != nil {
			return err
		}

		// When the response headers request arrives, fail abruptly by returning an
		// unavailable error.
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseHeaders() == nil {
			return fmt.Errorf("proc server got %v, want response headers", req)
		}
		return status.Error(codes.Unavailable, "abrupt stream failure in response header phase")
	})

	// Backend stub sends response header "test-header: original".
	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			if _, err := stream.Recv(); err != nil {
				return err
			}
			stream.SendHeader(metadata.Pairs("test-header", "original"))
			return stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: []byte("s1")},
			})
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:    v3procfilterpb.ProcessingMode_NONE,
			ResponseBodyMode:   v3procfilterpb.ProcessingMode_NONE,
			ResponseHeaderMode: v3procfilterpb.ProcessingMode_SEND,
		},
		FailureModeAllow: true,
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
		t.Fatalf("stream.Send(c1) failed: %v", err)
	}

	// Calling Header() should return the unmutated response header.
	got, err := stream.Header()
	if err != nil {
		t.Fatalf("Header() failed: %v", err)
	}
	if vals := got.Get(testHeaderKey); len(vals) != 1 || vals[0] != originalVal {
		t.Fatalf("Header() returned %v, want test-header containing 'original'", got)
	}
	m, err := stream.Recv()
	if err != nil {
		t.Fatalf("stream.Recv() failed: %v", err)
	}
	if got, want := string(m.GetPayload().GetBody()), "s1"; got != want {
		t.Fatalf("Got response %q, want %q", got, want)
	}

}

// TestStreamFailureBodyPhaseDeny tests various external processor failures
// during the request body phase when failure_mode_allow is false, verifying
// that the RPC fails.
func (s) TestStreamFailureBodyPhaseDeny(t *testing.T) {
	tests := []struct {
		name            string
		processFunc     func(v3procservicegrpc.ExternalProcessor_ProcessServer) error
		wantMsgContains string
	}{
		{
			name: "AbruptStreamFailure",
			processFunc: func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				// Receive request headers and respond with no mutations.
				req, err := stream.Recv()
				if err != nil {
					return err
				}
				if req.GetRequestHeaders() == nil {
					return fmt.Errorf("proc server got %v, want request headers", req)
				}
				resp := requestHeadersResponse(nil, nil)
				if err := stream.Send(resp); err != nil {
					return err
				}

				// When the request body message arrives, fail abruptly by returning an
				// unavailable error.
				if _, err = stream.Recv(); err != nil {
					return err
				}
				return status.Error(codes.Unavailable, "abrupt stream failure in body phase")
			},
			wantMsgContains: "abrupt stream failure in body phase",
		},
		{
			name: "GrpcMessageCompressedUnsupported",
			processFunc: func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				// Receive request headers and respond with no mutations.
				req, err := stream.Recv()
				if err != nil {
					return err
				}
				if req.GetRequestHeaders() == nil {
					return fmt.Errorf("proc server got %v, want request headers", req)
				}
				resp := requestHeadersResponse(nil, nil)
				if err := stream.Send(resp); err != nil {
					return err
				}

				// For the request body, respond with the unsupported compressed message
				// flag set to true.
				req, err = stream.Recv()
				if err != nil {
					return err
				}
				bodyBytes := req.GetRequestBody().GetBody()
				resp = &v3procservicepb.ProcessingResponse{
					Response: &v3procservicepb.ProcessingResponse_RequestBody{
						RequestBody: &v3procservicepb.BodyResponse{
							Response: &v3procservicepb.CommonResponse{
								Status: v3procservicepb.CommonResponse_CONTINUE,
								BodyMutation: &v3procservicepb.BodyMutation{
									Mutation: &v3procservicepb.BodyMutation_StreamedResponse{
										StreamedResponse: &v3procservicepb.StreamedBodyResponse{
											Body:                  bodyBytes,
											GrpcMessageCompressed: true,
										},
									},
								},
							},
						},
					},
				}
				return stream.Send(resp)
			},
			wantMsgContains: "external processor returned compressed grpc message which is not supported",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lisAddr, _ := startTestExtProcessor(t, tc.processFunc)

			// Backend stub handler simply calls Recv() and returns any error
			// encountered.
			stub := stubserver.StartTestService(t, &stubserver.StubServer{
				FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
					_, err := stream.Recv()
					return err
				},
			})
			defer stub.Stop()

			cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
				ProcessingMode: &v3procfilterpb.ProcessingMode{
					RequestHeaderMode: v3procfilterpb.ProcessingMode_SEND,
					RequestBodyMode:   v3procfilterpb.ProcessingMode_GRPC,
				},
				FailureModeAllow: false,
			}, stub.Address)
			if err != nil {
				t.Fatalf("Failed to dial: %v", err)
			}
			defer cc.Close()
			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			client := testgrpc.NewTestServiceClient(cc)
			stream, err := client.FullDuplexCall(ctx)
			if err != nil {
				t.Fatalf("FullDuplexCall() failed: %v", err)
			}

			if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
				t.Fatalf("stream.Send(c1) failed: %v", err)
			}

			_, err = stream.Recv()
			if got, want := status.Code(err), codes.Internal; got != want {
				t.Fatalf("stream.Recv returned error code %v, want %v (error: %v)", got, want, err)
			}
			if tc.wantMsgContains != "" && !strings.Contains(err.Error(), tc.wantMsgContains) {
				t.Fatalf("stream.Recv() returned err %v, want error containing %q", err, tc.wantMsgContains)
			}
		})
	}
}

// TestUnaryFailureBodyPhaseDeny tests the scenario where the external processor
// stream fails abruptly during the request body phase of a Unary RPC while
// failure_mode_allow is false. Verifies that the Unary RPC fails with status
// code Internal.
func (s) TestUnaryFailureBodyPhaseDeny(t *testing.T) {
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive request headers and respond with no mutations.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("proc server got %v, want request headers", req)
		}
		resp := requestHeadersResponse(nil, nil)
		if err := stream.Send(resp); err != nil {
			return err
		}

		// When the request body message arrives, fail abruptly by returning an
		// unavailable error.
		if _, err = stream.Recv(); err != nil {
			return err
		}

		return status.Error(codes.Unavailable, "abrupt stream failure in body phase")
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		UnaryCallF: func(_ context.Context, in *testpb.SimpleRequest) (*testpb.SimpleResponse, error) {
			return &testpb.SimpleResponse{Payload: in.GetPayload()}, nil
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode: v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:   v3procfilterpb.ProcessingMode_GRPC,
		},
		FailureModeAllow: false,
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	reqMsg := &testpb.SimpleRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}
	_, err = client.UnaryCall(ctx, reqMsg)
	if got, want := status.Code(err), codes.Internal; got != want {
		t.Fatalf("UnaryCall() returned status code: %v, want %v", got, want)
	}
}

// TestClientTrailer tests the scenario where client stream trailers are
// inspected both early and post-stream. Verifies that calling Trailer()
// prematurely returns nil, and calling it after the stream has finished
// correctly triggers processor trailer mutation and returns the final mutated
// metadata.
func (s) TestClientTrailer(t *testing.T) {
	const (
		testTrailerKey = "test-trailer"
		originalVal    = "original"
		mutatedVal     = "mutated-val"
	)
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive request header and respond with no mutations.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("proc server got %v, want request headers", req)
		}
		resp := requestHeadersResponse(nil, nil)
		if err := stream.Send(resp); err != nil {
			return err
		}

		// Receive response header and respond with no mutations.
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseHeaders() == nil {
			return fmt.Errorf("proc server got %v, want response headers", req)
		}
		resp = responseHeadersResponse(nil, nil)
		if err := stream.Send(resp); err != nil {
			return err
		}

		// When the response trailers arrive, return a response instructing the
		// filter to set the trailer "test-trailer: mutated-val".
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseTrailers() == nil {
			return fmt.Errorf("proc server got %v, want response trailers", req)
		}
		resp = &v3procservicepb.ProcessingResponse{
			Response: &v3procservicepb.ProcessingResponse_ResponseTrailers{
				ResponseTrailers: &v3procservicepb.TrailersResponse{
					HeaderMutation: &v3procservicepb.HeaderMutation{
						SetHeaders: []*v3corepb.HeaderValueOption{
							{
								Header: &v3corepb.HeaderValue{
									Key:   testTrailerKey,
									Value: mutatedVal,
								},
							},
						},
					},
				},
			},
		}
		return stream.Send(resp)
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			// Read c1.
			req, err := stream.Recv()
			if err != nil {
				return err
			}
			if string(req.GetPayload().GetBody()) != reqBodyC1 {
				return fmt.Errorf("unexpected request: %q", req.GetPayload().GetBody())
			}
			// Send response message s1.
			if err := stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: []byte(respBodyS1)},
			}); err != nil {
				return err
			}
			// Read c2.
			req, err = stream.Recv()
			if err != nil {
				return err
			}
			if string(req.GetPayload().GetBody()) != reqBodyC2 {
				return fmt.Errorf("unexpected request: %q", req.GetPayload().GetBody())
			}
			// Set trailer.
			stream.SetTrailer(metadata.Pairs(testTrailerKey, originalVal))
			return nil
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}
	// Premature Trailer() call before any Recv should return nil.
	if got := stream.Trailer(); got != nil {
		t.Fatalf("Trailer() prematurely returned non-nil metadata: %v, want nil", got)
	}

	// Send request message c1.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}

	// Trailer() call before CloseSend/Recv returns EOF should return nil.
	if got := stream.Trailer(); got != nil {
		t.Fatalf("Trailer() prematurely returned non-nil metadata: %v, want nil", got)
	}

	// Recv s1 response message.
	respMsg, err := stream.Recv()
	if err != nil {
		t.Fatalf("stream.Recv() failed: %v", err)
	}
	if got, want := string(respMsg.GetPayload().GetBody()), respBodyS1; got != want {
		t.Fatalf("Got response %q, want %q", got, want)
	}

	// Trailer() call before sending c2 (so server hasn't sent trailers) should
	// return nil.
	if got := stream.Trailer(); got != nil {
		t.Fatalf("Trailer() prematurely returned non-nil metadata: %v, want nil", got)
	}

	// Send request message c2.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC2)}}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}

	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}

	// Read until EOF.
	for {
		_, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("stream.Recv() failed: %v", err)
		}
	}

	// Calling Trailer() after stream has finished should return the mutated
	// trailers.
	got := stream.Trailer()
	if vals := got.Get(testTrailerKey); len(vals) != 2 || vals[1] != mutatedVal {
		t.Fatalf("Trailer() returned %v, want test-trailer containing mutated-val", got)
	}
}

// TestImmediateResponseTrailers tests the scenario where an immediate response
// is received during the trailers event phase. Verifies that the filter
// correctly sets the terminal status and merges any specified mutation headers
// into the stream trailers.
func (s) TestImmediateResponseTrailers(t *testing.T) {
	const (
		testTrailerKey      = "test-trailer"
		originalVal         = "original"
		immediateMutatedVal = "mutated-immediate-val"
	)
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		for {
			req, err := stream.Recv()
			if err != nil {
				if err == io.EOF {
					return nil
				}
				return err
			}
			var resp *v3procservicepb.ProcessingResponse
			switch {
			case req.GetRequestHeaders() != nil:
				// Send a response for request header with no mutations.
				resp = requestHeadersResponse(nil, nil)
			case req.GetResponseHeaders() != nil:
				// Send a response for response header with no mutations.
				resp = responseHeadersResponse(nil, nil)
			case req.GetResponseTrailers() != nil:
				// When the response trailers arrive, return an immediate response with
				// permission denied status and a header mutation instructing the filter
				// to set "test-trailer: mutated-immediate-val".
				resp = &v3procservicepb.ProcessingResponse{
					Response: &v3procservicepb.ProcessingResponse_ImmediateResponse{
						ImmediateResponse: &v3procservicepb.ImmediateResponse{
							GrpcStatus: &v3procservicepb.GrpcStatus{
								Status: uint32(codes.PermissionDenied),
							},
							Details: "denied on trailers",
							Headers: &v3procservicepb.HeaderMutation{
								SetHeaders: []*v3corepb.HeaderValueOption{
									{
										Header: &v3corepb.HeaderValue{
											Key:   testTrailerKey,
											Value: immediateMutatedVal,
										},
										AppendAction: v3corepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
									},
								},
							},
						},
					},
				}
			default:
				return fmt.Errorf("unexpected request: %v", req)
			}
			if err := stream.Send(resp); err != nil {
				return err
			}
			if req.GetResponseTrailers() != nil {
				return nil
			}
		}
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			// Read c1.
			if _, err := stream.Recv(); err != nil {
				return err
			}
			// Send response message s1.
			if err := stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: []byte(respBodyS1)},
			}); err != nil {
				return err
			}
			// Set trailer.
			stream.SetTrailer(metadata.Pairs(testTrailerKey, originalVal))
			return nil
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send request message c1.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}

	// Recv s1 response message.
	respMsg, err := stream.Recv()
	if err != nil {
		t.Fatalf("stream.Recv() failed: %v", err)
	}
	if got, want := string(respMsg.GetPayload().GetBody()), respBodyS1; got != want {
		t.Fatalf("Got response %q, want %q", got, want)
	}

	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}
	for {
		_, err := stream.Recv()
		if status.Code(err) == codes.PermissionDenied {
			break
		}
		if err != nil {
			t.Fatalf("stream.Recv() failed: %v", err)
		}
	}
	// Trailer() should return the headers included in the ImmediateResponse.
	gotTrailer := stream.Trailer()
	if got := gotTrailer.Get(testTrailerKey); len(got) != 1 || got[0] != immediateMutatedVal {
		t.Fatalf("Trailer() returned %v, want test-trailer containing mutated-immediate-val", gotTrailer)
	}
}

// TestImmediateResponseTrailersOK tests the scenario where an immediate response
// with an OK status is received during the trailers event phase. Verifies that
// the status from the immediate response replaces the one sent by the backend,
// so that the RPC succeeds.
func (s) TestImmediateResponseTrailersOK(t *testing.T) {
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseTrailers() == nil {
			return fmt.Errorf("proc server got %v, want response trailers", req)
		}
		return stream.Send(&v3procservicepb.ProcessingResponse{
			Response: &v3procservicepb.ProcessingResponse_ImmediateResponse{
				ImmediateResponse: &v3procservicepb.ImmediateResponse{
					GrpcStatus: &v3procservicepb.GrpcStatus{Status: uint32(codes.OK)},
				},
			},
		})
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			if err := stream.Send(&testpb.StreamingOutputCallResponse{}); err != nil {
				return err
			}
			return status.Error(codes.Aborted, "backend error")
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SKIP,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	stream, err := testgrpc.NewTestServiceClient(cc).FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("stream.Recv() failed: %v", err)
	}
	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() returned error %v, want %v", err, io.EOF)
	}
}

// TestImmediateResponseTrailersOKWithoutMessage tests the scenario where the
// backend fails an RPC without sending a response message, and an immediate
// response with an OK status is received during the trailers event phase.
// Verifies that an RPC that is not server-streaming fails with INTERNAL, because
// it cannot succeed without a response message.
func (s) TestImmediateResponseTrailersOKWithoutMessage(t *testing.T) {
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseTrailers() == nil {
			return fmt.Errorf("proc server got %v, want response trailers", req)
		}
		return stream.Send(&v3procservicepb.ProcessingResponse{
			Response: &v3procservicepb.ProcessingResponse_ImmediateResponse{
				ImmediateResponse: &v3procservicepb.ImmediateResponse{
					GrpcStatus: &v3procservicepb.GrpcStatus{Status: uint32(codes.OK)},
				},
			},
		})
	})

	// Send the headers first, because the trailers of a trailers-only response
	// are processed as headers.
	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		UnaryCallF: func(ctx context.Context, _ *testpb.SimpleRequest) (*testpb.SimpleResponse, error) {
			if err := grpc.SendHeader(ctx, metadata.Pairs("key", "value")); err != nil {
				return nil, err
			}
			return nil, status.Error(codes.Aborted, "backend error")
		},
		StreamingInputCallF: func(stream testgrpc.TestService_StreamingInputCallServer) error {
			if err := stream.SendHeader(metadata.Pairs("key", "value")); err != nil {
				return err
			}
			return status.Error(codes.Aborted, "backend error")
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SKIP,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	client := testgrpc.NewTestServiceClient(cc)

	tests := []struct {
		name string
		call func(context.Context) error
	}{
		{
			name: "Unary",
			call: func(ctx context.Context) error {
				_, err := client.UnaryCall(ctx, &testpb.SimpleRequest{})
				return err
			},
		},
		{
			name: "ClientStreaming",
			call: func(ctx context.Context) error {
				stream, err := client.StreamingInputCall(ctx)
				if err != nil {
					return err
				}
				_, err = stream.CloseAndRecv()
				return err
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()
			err := tc.call(ctx)
			if got, want := status.Code(err), codes.Internal; got != want {
				t.Fatalf("RPC failed with error %v, want code %v", err, want)
			}
			if want := "received no response message"; !strings.Contains(err.Error(), want) {
				t.Fatalf("RPC failed with error %v, want an error that contains %q", err, want)
			}
		})
	}
}

// TestImmediateResponseBody tests the scenario where an immediate response
// is received mid-stream during message body processing. Verifies that the
// filter correctly terminates the RPC with the specified status and error
// details.
func (s) TestImmediateResponseBody(t *testing.T) {
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		for {
			req, err := stream.Recv()
			if err != nil {
				if err == io.EOF {
					return nil
				}
				return err
			}
			var resp *v3procservicepb.ProcessingResponse
			switch {
			case req.GetRequestHeaders() != nil:
				// Send a response for request header with no mutations.
				resp = requestHeadersResponse(nil, nil)
			case req.GetRequestBody() != nil:
				// When the request body arrives, return an immediate response with
				// permission denied status and a header mutation instructing the filter
				// to set "test-trailer: mutated-body-val".
				resp = &v3procservicepb.ProcessingResponse{
					Response: &v3procservicepb.ProcessingResponse_ImmediateResponse{
						ImmediateResponse: &v3procservicepb.ImmediateResponse{
							GrpcStatus: &v3procservicepb.GrpcStatus{
								Status: uint32(codes.PermissionDenied),
							},
							Details: "denied on body",
						},
					},
				}
			default:
				return fmt.Errorf("unexpected request: %v", req)
			}
			if err := stream.Send(resp); err != nil {
				return err
			}
		}
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			// Wait for client request message before returning.
			if _, err := stream.Recv(); err != nil {
				return err
			}
			return nil
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode: v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:   v3procfilterpb.ProcessingMode_GRPC,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send request message c1 to trigger body processing.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}

	// Calling Recv() should fail with PermissionDenied and details from the
	// ImmediateResponse.
	_, err = stream.Recv()
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("stream.Recv() returned error: %v, want PermissionDenied", err)
	}
	wantErr := "denied on body"
	if !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("stream.Recv() returned error %v, want it to contain %q", err, wantErr)
	}
}

// TestRequestAttributes tests the scenario where request attributes are
// configured on the filter. Verifies that all requested attribute fields are
// correctly constructed and transmitted within the processing request sent to
// the external processor.
func (s) TestRequestAttributes(t *testing.T) {
	const (
		serviceName   = "test-service"
		refererAttr   = "http://example.com"
		userAgentAttr = "test-user-agent"
		reqIDAttr     = "req-12345"
		methodAttr    = "POST"
		pathAttr      = "/grpc.testing.TestService/EmptyCall"
	)
	allAttrs := []string{
		"request.path",
		"request.url_path",
		"request.host",
		"request.scheme",
		"request.method",
		"request.headers",
		"request.referer",
		"request.useragent",
		"request.time",
		"request.id",
		"request.protocol",
		"request.query",
	}

	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// When the request headers arrive, inspect the processing request
		// attributes map.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		// Verify that the attribute map contains the key
		// "envoy.filters.http.ext_proc" and check its fields.
		attrs := req.GetAttributes()
		if attrs == nil {
			return fmt.Errorf("got nil attributes in ProcessingRequest, want non-nil")
		}
		reqStruct, ok := attrs["envoy.filters.http.ext_proc"]
		if !ok {
			return fmt.Errorf("missing key 'envoy.filters.http.ext_proc' in attributes map")
		}

		fields := reqStruct.GetFields()

		// Verify that unset attributes such as scheme, time, and protocol are not
		// present in the fields.
		unsetAttrs := []string{
			"request.scheme",
			"request.time",
			"request.protocol",
		}
		for _, attr := range unsetAttrs {
			if _, exists := fields[attr]; exists {
				return fmt.Errorf("got attribute %q set to %v, want unset", attr, fields[attr])
			}
		}

		// Verify specific field values.
		if got, want := fields["request.method"].GetStringValue(), methodAttr; got != want {
			return fmt.Errorf("request.method = %q, want %q", got, want)
		}
		if got, want := fields["request.path"].GetStringValue(), pathAttr; got != want {
			return fmt.Errorf("request.path = %q, want %q", got, want)
		}
		if got, want := fields["request.referer"].GetStringValue(), refererAttr; got != want {
			return fmt.Errorf("request.referer = %q, want %q", got, want)
		}
		if got, want := fields["request.useragent"].GetStringValue(), userAgentAttr; got != want {
			return fmt.Errorf("request.useragent = %q, want %q", got, want)
		}
		if got, want := fields["request.id"].GetStringValue(), reqIDAttr; got != want {
			return fmt.Errorf("request.id = %q, want %q", got, want)
		}
		if got, want := fields["request.host"].GetStringValue(), serviceName; got != want {
			return fmt.Errorf("request.host = %q, want %q", got, want)
		}
		if got, want := fields["request.query"].GetStringValue(), ""; got != want {
			return fmt.Errorf("request.query = %q, want %q", got, want)
		}

		resp := requestHeadersResponse(nil, nil)
		return stream.Send(resp)
	})

	stub := stubserver.StartTestService(t, nil)
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		RequestAttributes: allAttrs,
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseHeaderMode: v3procfilterpb.ProcessingMode_SKIP,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	callCtx := metadata.AppendToOutgoingContext(ctx, "referer", refererAttr, "user-agent", userAgentAttr, "x-request-id", reqIDAttr)
	if _, err := client.EmptyCall(callCtx, &testpb.Empty{}); err != nil {
		t.Fatalf("EmptyCall() failed: %v", err)
	}
}

// TestResponsePhaseValidationFailureDeny tests various server-side response
// validation failures during the response phase when failure_mode_allow is
// false, verifying that the RPC fails.
func (s) TestResponsePhaseValidationFailureDeny(t *testing.T) {
	tests := []struct {
		name            string
		processFunc     func(v3procservicegrpc.ExternalProcessor_ProcessServer) error
		wantMsgContains string
	}{
		{
			name: "OutOfOrderResponse",
			processFunc: func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				// Receive RequestHeaders and respond correctly.
				req, err := stream.Recv()
				if err != nil {
					return err
				}
				if req.GetRequestHeaders() == nil {
					return fmt.Errorf("proc server got %v, want RequestHeaders", req)
				}
				if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
					return err
				}
				var respHeadersReq, respBodyReq, reqBodyReq *v3procservicepb.ProcessingRequest
				r, err := stream.Recv()
				if err != nil {
					return err
				}
				if r.GetRequestBody() != nil {
					reqBodyReq = r
				}
				// Send request body back.
				if err := stream.Send(requestBodyResponse(reqBodyReq.GetRequestBody().GetBody())); err != nil {
					return err
				}

				// Receive the next requests (ResponseHeaders and ResponseBody).
				for i := 0; i < 2; i++ {
					r, err := stream.Recv()
					if err != nil {
						return err
					}
					switch {
					case r.GetResponseHeaders() != nil:
						respHeadersReq = r
					case r.GetResponseBody() != nil:
						respBodyReq = r
					}
					if respHeadersReq != nil && respBodyReq != nil {
						break
					}
				}
				if respBodyReq == nil {
					return fmt.Errorf("missing ResponseBody request")
				}

				// Respond to ResponseBody FIRST (before responding to ResponseHeaders)
				// This violates response ordering (ResponseHeaders was queued before
				// ResponseBody).
				if err := stream.Send(responseBodyResponse(respBodyReq.GetResponseBody().GetBody())); err != nil {
					return err
				}
				return nil
			},
			wantMsgContains: "external processor sent response body before sending response headers",
		},
		{
			name: "ResponseBodyEndOfStream",
			processFunc: func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				// Receive RequestHeaders and respond with no mutations.
				req, err := stream.Recv()
				if err != nil {
					return err
				}
				if req.GetRequestHeaders() == nil {
					return fmt.Errorf("proc server got %v, want RequestHeaders", req)
				}
				if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
					return err
				}

				reqBodyReq, err := stream.Recv()
				if err != nil {
					return err
				}
				if reqBodyReq.GetRequestBody() == nil {
					return fmt.Errorf("proc server got %v, want RequestBody", reqBodyReq)
				}
				// Send request body back.
				if err := stream.Send(requestBodyResponse(reqBodyReq.GetRequestBody().GetBody())); err != nil {
					return err
				}

				// Receive and echo the ResponseHeaders.
				respHeadersReq, err := stream.Recv()
				if err != nil {
					return err
				}
				if respHeadersReq.GetResponseHeaders() == nil {
					return fmt.Errorf("proc server got %v, want ResponseHeaders", respHeadersReq)
				}
				if err := stream.Send(responseHeadersResponse(nil, nil)); err != nil {
					return err
				}

				// Receive ResponseBody next.
				respBodyReq, err := stream.Recv()
				if err != nil {
					return err
				}
				if respBodyReq.GetResponseBody() == nil {
					return fmt.Errorf("proc server got %v, want ResponseBody", respBodyReq)
				}

				// Respond to ResponseBody but with EndOfStream set to true.
				bodyBytes := respBodyReq.GetResponseBody().GetBody()
				resp := &v3procservicepb.ProcessingResponse{
					Response: &v3procservicepb.ProcessingResponse_ResponseBody{
						ResponseBody: &v3procservicepb.BodyResponse{
							Response: &v3procservicepb.CommonResponse{
								Status: v3procservicepb.CommonResponse_CONTINUE,
								BodyMutation: &v3procservicepb.BodyMutation{
									Mutation: &v3procservicepb.BodyMutation_StreamedResponse{
										StreamedResponse: &v3procservicepb.StreamedBodyResponse{
											Body:        bodyBytes,
											EndOfStream: true,
										},
									},
								},
							},
						},
					},
				}
				return stream.Send(resp)
			},
			wantMsgContains: "external processor unexpectedly set end of stream in response body mutation",
		},
		{
			name: "UnexpectedResponseHeaderStatus",
			processFunc: func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				// Respond to request headers with no mutations.
				req, err := stream.Recv()
				if err != nil {
					return err
				}
				if req.GetRequestHeaders() == nil {
					return fmt.Errorf("proc server got %v, want RequestHeaders", req)
				}
				if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
					return err
				}

				// Receive and echo the request body.
				reqBodyReq, err := stream.Recv()
				if err != nil {
					return err
				}
				if reqBodyReq.GetRequestBody() == nil {
					return fmt.Errorf("proc server got %v, want RequestBody", reqBodyReq)
				}
				if err := stream.Send(requestBodyResponse(reqBodyReq.GetRequestBody().GetBody())); err != nil {
					return err
				}

				// Receive ResponseHeaders.
				respHeadersReq, err := stream.Recv()
				if err != nil {
					return err
				}
				if respHeadersReq.GetResponseHeaders() == nil {
					return fmt.Errorf("proc server got %v, want ResponseHeaders", respHeadersReq)
				}

				// Respond to ResponseHeaders with unsupported status
				// CONTINUE_AND_REPLACE.
				resp := &v3procservicepb.ProcessingResponse{
					Response: &v3procservicepb.ProcessingResponse_ResponseHeaders{
						ResponseHeaders: &v3procservicepb.HeadersResponse{
							Response: &v3procservicepb.CommonResponse{
								Status: v3procservicepb.CommonResponse_CONTINUE_AND_REPLACE,
							},
						},
					},
				}
				return stream.Send(resp)
			},
			wantMsgContains: "external processor returned unexpected status CONTINUE_AND_REPLACE for response headers, expected CONTINUE",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lisAddr, _ := startTestExtProcessor(t, tc.processFunc)

			// Backend stub sends response header "backend-header: present" and
			// response body "s1".
			stub := stubserver.StartTestService(t, &stubserver.StubServer{
				FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
					if _, err := stream.Recv(); err != nil {
						return err
					}
					// Send response headers and body without waiting for client.
					if err := stream.SendHeader(metadata.Pairs("backend-header", "present")); err != nil {
						return err
					}
					if err := stream.Send(&testpb.StreamingOutputCallResponse{Payload: &testpb.Payload{Body: []byte(respBodyS1)}}); err != nil {
						return err
					}
					return nil
				},
			})
			defer stub.Stop()

			cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
				ProcessingMode: &v3procfilterpb.ProcessingMode{
					RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
					RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
					ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
					ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
					ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
				},
				FailureModeAllow: false,
			}, stub.Address)
			if err != nil {
				t.Fatalf("Failed to dial: %v", err)
			}
			defer cc.Close()
			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			client := testgrpc.NewTestServiceClient(cc)
			stream, err := client.FullDuplexCall(ctx)
			if err != nil {
				t.Fatalf("FullDuplexCall() failed: %v", err)
			}

			if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
				t.Fatalf("stream.Send(c1) failed: %v", err)
			}

			// Verify Recv fails with status Internal and error message matching
			// expected validation failure.
			_, err = stream.Recv()
			if got, want := status.Code(err), codes.Internal; got != want {
				t.Fatalf("stream.Recv() returned status code %v, want %v", got, want)
			}
			if tc.wantMsgContains != "" && !strings.Contains(err.Error(), tc.wantMsgContains) {
				t.Fatalf("stream.Recv() returned err %v, want error containing %q", err, tc.wantMsgContains)
			}
		})
	}
}

// TestConcurrency executes a stream where client Recv is driven from the main
// goroutine, while Send, CloseSend, and context cancellation run in separate
// concurrent goroutines.
func (s) TestConcurrency(t *testing.T) {
	lisAddr, stopMockServer := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		for {
			req, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			var resp *v3procservicepb.ProcessingResponse
			switch {
			case req.GetRequestHeaders() != nil:
				// Send a response for request header with no mutations.
				resp = requestHeadersResponse(nil, nil)
			case req.GetRequestBody() != nil:
				// For the request body, echo the payload back unchanged.
				resp = requestBodyResponse(req.GetRequestBody().GetBody())
			default:
				resp = &v3procservicepb.ProcessingResponse{}
			}
			if err := stream.Send(resp); err != nil {
				return err
			}
		}
	})

	// Backend stub continually receives messages and echoes payloads back.
	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			for {
				in, err := stream.Recv()
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
				if err := stream.Send(&testpb.StreamingOutputCallResponse{
					Payload: &testpb.Payload{Body: in.GetPayload().GetBody()},
				}); err != nil {
					return err
				}
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_NONE,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("Failed to start stream: %v", err)
	}

	// Send initial message to establish the stream and headers.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{
		Payload: &testpb.Payload{Body: []byte(reqBodyC1)},
	}); err != nil {
		t.Fatalf("Send(c1) failed: %v", err)
	}

	// Receive the first response.
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("Recv() failed: %v", err)
	}

	var wg sync.WaitGroup

	// Send concurrently in a background goroutine.
	wg.Go(func() {
		for j := 0; j < 50; j++ {
			if err := stream.Send(&testpb.StreamingOutputCallRequest{
				Payload: &testpb.Payload{Body: fmt.Appendf(nil, "body-%d", j)},
			}); err != nil {
				break
			}
			if j == 10 {
				wg.Go(func() {
					stopMockServer()
				})
			}
		}
		_ = stream.CloseSend()
	})

	var recvErr error
	for {
		if _, err := stream.Recv(); err != nil {
			recvErr = err
			break
		}
	}

	if recvErr == io.EOF {
		t.Fatalf("Stream completed gracefully (EOF) but expected it to fail due to server shutdown")
	}
	if got, want := status.Code(recvErr), codes.Internal; got != want {
		t.Fatalf("Stream failed with status code %v, want %v (error: %v)", got, want, recvErr)
	}
	wg.Wait()
}

// TestStreamTimeoutBodyPhaseAllow tests the scenario where the external
// processor becomes unresponsive mid-stream during message body processing and
// the configured stream timeout is reached. Verifies that even when
// failure_mode_allow is true, the RPC terminates with an Internal error once
// body processing has started.
func (s) TestStreamTimeoutBodyPhaseAllow(t *testing.T) {
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		for {
			req, err := stream.Recv()
			if err != nil {
				return err
			}
			if req.GetRequestHeaders() != nil {
				if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
					return err
				}
			} else if req.GetRequestBody() != nil {
				// Block until the stream context is canceled or times out.
				<-stream.Context().Done()
				return stream.Context().Err()
			}
		}
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			in, err := stream.Recv()
			if err != nil {
				return err
			}
			return stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: in.GetPayload(),
			})
		},
	})
	defer stub.Stop()

	extProcConfig := &v3procfilterpb.ExternalProcessor{
		GrpcService: &v3corepb.GrpcService{
			// Use 100ms instead of defaultTestShortTimeout (10ms) to protect against
			// slow connections, for example where the processor RPC fails before the
			// data plane stream is even connected, which would cause the test to fail
			// in the header phase itself.
			Timeout: durationpb.New(100 * time.Millisecond),
		},
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode: v3procfilterpb.ProcessingMode_SKIP,
			RequestBodyMode:   v3procfilterpb.ProcessingMode_GRPC,
		},
		FailureModeAllow: true,
	}
	cc, err := setupTestClient(t, lisAddr, extProcConfig, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
		t.Fatalf("stream.Send(c1) failed: %v", err)
	}

	_, err = stream.Recv()
	if status.Code(err) != codes.Internal {
		t.Fatalf("stream.Recv() returned error: %v, want Internal", err)
	}
	if !strings.Contains(err.Error(), "DeadlineExceeded") {
		t.Fatalf("stream.Recv() returned error %v, want it to contain 'DeadlineExceeded'", err)
	}
}

// TestDataplaneStreamCreationFailure tests the scenario where the external
// processor handshake (sending and receiving request headers) succeeds, but the
// subsequent attempt to connect to the backend (data plane stream) fails.
// Verifies that the data plane RPC fails and the external processor stream is
// cleanly terminated.
func (s) TestDataplaneStreamCreationFailure(t *testing.T) {
	procStreamClosed := grpcsync.NewEvent()
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("proc server got %v, want request headers", req)
		}
		if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
			return err
		}
		// Subsequent Recv should fail when the data plane stream creation fails and
		// cancels the filter context.
		if _, err = stream.Recv(); err != nil {
			procStreamClosed.Fire()
			return nil
		}
		return fmt.Errorf("got nil error, want processor stream to close upon backend failure")
	})

	lis, err := testutils.LocalTCPListener()
	if err != nil {
		t.Fatalf("testutils.LocalTCPListener() failed: %v", err)
	}
	closedBackendAddr := lis.Addr().String()
	lis.Close()

	extProcConfig := &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode: v3procfilterpb.ProcessingMode_SEND,
		},
		FailureModeAllow: true,
	}
	cc, err := setupTestClient(t, lisAddr, extProcConfig, closedBackendAddr)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}
	stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}})
	_, err = stream.Recv()
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("stream.Recv() returned error: %v, want Unavailable", err)
	}

	select {
	case <-procStreamClosed.Done():
	case <-ctx.Done():
		t.Fatal("Timeout waiting for processor stream to close after backend failure")
	}
}

// TestObservabilityAllSendUnary tests the scenario where the ExtProc filter is
// configured with all processing modes set to SEND/GRPC and ObservabilityMode
// is true. Verifies that the client correctly forwards headers and bodies to
// the processor with ObservabilityMode=true, does not expect any responses
// back, and successfully completes the Unary RPC.
func (s) TestObservabilityAllSendUnary(t *testing.T) {
	reqCh := make(chan *v3procservicepb.ProcessingRequest, 6)
	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		defer close(reqCh)
		for {
			req, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			reqCh <- req
		}
	})

	// Start a test stub service.
	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		UnaryCallF: func(_ context.Context, in *testpb.SimpleRequest) (*testpb.SimpleResponse, error) {
			// Just echo the request payload back as the response.
			return &testpb.SimpleResponse{
				Payload: in.GetPayload(),
			}, nil
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
		ObservabilityMode:    true,
		DeferredCloseTimeout: durationpb.New(defaultTestShortTimeout),
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	// Make the Unary call and verify it succeeds and returns the echoed payload.
	reqMsg := &testpb.SimpleRequest{
		Payload: &testpb.Payload{
			Body: []byte("hello-extproc-echo"),
		},
	}
	resp, err := client.UnaryCall(ctx, reqMsg)
	if err != nil {
		t.Fatalf("UnaryCall() failed: %v", err)
	}
	if got, want := string(resp.GetPayload().GetBody()), "hello-extproc-echo"; got != want {
		t.Fatalf("UnaryCall() payload = %q, want %q", got, want)
	}

	gotEvents := make(map[string]bool)
	for req := range reqCh {
		if got, want := req.ObservabilityMode, true; got != want {
			t.Fatalf("req.ObservabilityMode = %v, want %v", got, want)
		}

		switch {
		case req.GetRequestHeaders() != nil:
			gotEvents["RequestHeaders"] = true
		case req.GetRequestBody() != nil:
			body := req.GetRequestBody()
			if body.GetEndOfStreamWithoutMessage() {
				gotEvents["RequestBodyEOF"] = true
			} else {
				gotEvents["RequestBodyMessage"] = true
				reqPayload := &testpb.SimpleRequest{}
				if err := proto.Unmarshal(body.GetBody(), reqPayload); err != nil {
					t.Fatalf("proto.Unmarshal(%v) failed: %v", body.GetBody(), err)
				}
				if got, want := string(reqPayload.GetPayload().GetBody()), "hello-extproc-echo"; got != want {
					t.Fatalf("RequestBody payload = %q, want %q", got, want)
				}
			}
		case req.GetResponseHeaders() != nil:
			gotEvents["ResponseHeaders"] = true
		case req.GetResponseBody() != nil:
			gotEvents["ResponseBody"] = true
			if got := len(req.GetResponseBody().GetBody()); got == 0 {
				t.Fatalf("len(ResponseBody) = 0, want > 0")
			}
		case req.GetResponseTrailers() != nil:
			gotEvents["ResponseTrailers"] = true
		}
	}

	wantEvents := []string{
		"RequestHeaders",
		"RequestBodyMessage",
		"RequestBodyEOF",
		"ResponseHeaders",
		"ResponseBody",
		"ResponseTrailers",
	}
	for _, k := range wantEvents {
		if !gotEvents[k] {
			t.Fatalf("Proc server did not receive event %q", k)
		}
	}
}

// TestObservabilitySkipProcessingModes verifies that when processing modes are
// set to NONE, the ExtProc filter in observability mode suppresses sending
// those respective request messages to the external processor.
func (s) TestObservabilitySkipProcessingModes(t *testing.T) {
	reqCh := make(chan *v3procservicepb.ProcessingRequest, 1)
	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		defer close(reqCh)
		for {
			req, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			reqCh <- req
		}
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		UnaryCallF: func(_ context.Context, in *testpb.SimpleRequest) (*testpb.SimpleResponse, error) {
			return &testpb.SimpleResponse{Payload: in.GetPayload()}, nil
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_NONE,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_NONE,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SKIP,
		},
		ObservabilityMode:    true,
		DeferredCloseTimeout: durationpb.New(defaultTestShortTimeout),
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	reqMsg := &testpb.SimpleRequest{Payload: &testpb.Payload{Body: []byte("hello-skip")}}
	resp, err := client.UnaryCall(ctx, reqMsg)
	if err != nil {
		t.Fatalf("UnaryCall() failed: %v", err)
	}
	if got, want := string(resp.GetPayload().GetBody()), "hello-skip"; got != want {
		t.Fatalf("UnaryCall() payload = %q, want %q", got, want)
	}

	gotEvents := make(map[string]bool)
	for req := range reqCh {
		switch {
		case req.GetRequestHeaders() != nil:
			gotEvents["RequestHeaders"] = true
		case req.GetRequestBody() != nil:
			gotEvents["RequestBody"] = true
		case req.GetResponseHeaders() != nil:
			gotEvents["ResponseHeaders"] = true
		case req.GetResponseBody() != nil:
			gotEvents["ResponseBody"] = true
		case req.GetResponseTrailers() != nil:
			gotEvents["ResponseTrailers"] = true
		}
	}

	if !gotEvents["RequestHeaders"] {
		t.Fatalf("Proc server did not receive RequestHeaders")
	}
	if gotEvents["RequestBody"] || gotEvents["ResponseHeaders"] || gotEvents["ResponseBody"] || gotEvents["ResponseTrailers"] {
		t.Fatalf("Proc server received unexpected skipped messages = %+v", gotEvents)
	}
}

// TestAllSendStreaming tests the scenario where the ExtProc filter is
// configured with all processing modes set to SEND/GRPC and ObservabilityMode
// is true, for a bidirectional streaming RPC. Verifies that the client
// correctly forwards headers and bodies to the processor with
// ObservabilityMode=true, does not expect any responses back, and successfully
// completes the streaming RPC.
func (s) TestObservabilityAllSendStreaming(t *testing.T) {
	reqCh := make(chan *v3procservicepb.ProcessingRequest, 8)
	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		defer close(reqCh)
		for {
			req, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			reqCh <- req
		}
	})

	// Start a test stub service.
	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			// Read client headers
			if _, ok := metadata.FromIncomingContext(stream.Context()); !ok {
				return status.Error(codes.InvalidArgument, "missing incoming metadata")
			}
			// Send response headers
			if err := stream.SendHeader(metadata.Pairs("x-resp-header-from-server", "present")); err != nil {
				return err
			}
			for {
				req, err := stream.Recv()
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
				if err := stream.Send(&testpb.StreamingOutputCallResponse{
					Payload: req.GetPayload(),
				}); err != nil {
					return err
				}
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
		ObservabilityMode:    true,
		DeferredCloseTimeout: durationpb.New(defaultTestShortTimeout),
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	messages := [][]byte{
		[]byte("c1"),
		[]byte("c2"),
	}

	for _, msg := range messages {
		reqMsg := &testpb.StreamingOutputCallRequest{
			Payload: &testpb.Payload{
				Body: msg,
			},
		}
		if err := stream.Send(reqMsg); err != nil {
			t.Fatalf("stream.Send(%q) = %v, want nil", string(msg), err)
		}

		resp, err := stream.Recv()
		if err != nil {
			t.Fatalf("stream.Recv() failed: %v", err)
		}
		if got, want := string(resp.GetPayload().GetBody()), string(msg); got != want {
			t.Fatalf("stream.Recv() payload = %q, want %q", got, want)
		}
	}

	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() = %v, want nil", err)
	}

	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() returned error: %v, want EOF", err)
	}

	// Collect all processing requests received by the external processor server.
	var reqs []*v3procservicepb.ProcessingRequest
	for req := range reqCh {
		reqs = append(reqs, req)
	}

	if got, want := len(reqs), 8; got != want {
		t.Fatalf("len(reqs) = %v, want %v", got, want)
	}

	for _, req := range reqs {
		if got, want := req.ObservabilityMode, true; got != want {
			t.Fatalf("req.ObservabilityMode = %v, want %v", got, want)
		}
	}

	// Request headers.
	if got := reqs[0].GetRequestHeaders(); got == nil {
		t.Fatalf("RequestHeaders = nil, want non-nil RequestHeaders")
	}

	// First request body message (c1).
	if got := reqs[1].GetRequestBody(); got == nil {
		t.Fatalf("First RequestBody = nil, want non-nil RequestBody")
	} else {
		reqMsg := &testpb.StreamingOutputCallRequest{}
		if err := proto.Unmarshal(got.GetBody(), reqMsg); err != nil {
			t.Fatalf("proto.Unmarshal(%v) failed: %v", got.GetBody(), err)
		}
		if gotPayload, wantPayload := string(reqMsg.GetPayload().GetBody()), "c1"; gotPayload != wantPayload {
			t.Fatalf("First RequestBody payload = %q, want %q", gotPayload, wantPayload)
		}
	}

	// Response headers.
	if got := reqs[2].GetResponseHeaders(); got == nil {
		t.Fatalf("ResponseHeaders = nil, want non-nil ResponseHeaders")
	}

	// First response body message (c1).
	if got := reqs[3].GetResponseBody(); got == nil {
		t.Fatalf("First ResponseBody = nil, want non-nil ResponseBody")
	} else if gotLen := len(got.GetBody()); gotLen == 0 {
		t.Fatal("len(First ResponseBody.GetBody()) = 0, want > 0")
	}

	// Second request body message (c2).
	if got := reqs[4].GetRequestBody(); got == nil {
		t.Fatalf("Second RequestBody = nil, want non-nil RequestBody")
	} else {
		reqMsg := &testpb.StreamingOutputCallRequest{}
		if err := proto.Unmarshal(got.GetBody(), reqMsg); err != nil {
			t.Fatalf("proto.Unmarshal(%v) failed: %v", got.GetBody(), err)
		}
		if gotPayload, wantPayload := string(reqMsg.GetPayload().GetBody()), "c2"; gotPayload != wantPayload {
			t.Fatalf("Second RequestBody payload = %q, want %q", gotPayload, wantPayload)
		}
	}

	// Second response body message (c2).
	if got := reqs[5].GetResponseBody(); got == nil {
		t.Fatalf("Second ResponseBody = nil, want non-nil ResponseBody")
	} else if gotLen := len(got.GetBody()); gotLen == 0 {
		t.Fatal("len(Second ResponseBody.GetBody()) = 0, want > 0")
	}

	// Request body EOF.
	if got := reqs[6].GetRequestBody(); got == nil {
		t.Fatalf("RequestBody EOF = nil, want non-nil RequestBody")
	} else if gotEOS, wantEOS := got.GetEndOfStreamWithoutMessage(), true; gotEOS != wantEOS {
		t.Fatalf("RequestBody EndOfStreamWithoutMessage = %v, want %v", gotEOS, wantEOS)
	}

	// Response trailers.
	if got := reqs[7].GetResponseTrailers(); got == nil {
		t.Fatalf("ResponseTrailers = nil, want non-nil ResponseTrailers")
	}
}

// TestDeferredCloseTimeout verifies that in observability mode, the client
// delays closing the processor stream by the configured DeferredCloseTimeout
// duration after the data plane RPC has completed.
func (s) TestObservabilityDeferredCloseTimeout(t *testing.T) {
	var procCancelErr error
	procDone := make(chan struct{})
	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		defer close(procDone)
		for {
			_, err := stream.Recv()
			if err != nil {
				<-stream.Context().Done()
				procCancelErr = stream.Context().Err()
				return nil
			}
		}
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		UnaryCallF: func(_ context.Context, in *testpb.SimpleRequest) (*testpb.SimpleResponse, error) {
			return &testpb.SimpleResponse{Payload: in.GetPayload()}, nil
		},
	})
	defer stub.Stop()

	const delay = 200 * time.Millisecond
	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode: v3procfilterpb.ProcessingMode_SEND,
		},
		ObservabilityMode:    true,
		DeferredCloseTimeout: durationpb.New(delay),
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	// Perform the UnaryCall and verify it succeeds.
	_, err = client.UnaryCall(ctx, &testpb.SimpleRequest{Payload: &testpb.Payload{Body: []byte("a")}})
	if err != nil {
		t.Fatalf("UnaryCall() failed: %v", err)
	}

	// Verify that the external processor stream was not closed immediately.
	select {
	case <-procDone:
		t.Fatal("Processor stream closed immediately upon RPC completion; expected deferred close delay")
	case <-time.After(defaultTestShortTimeout):
	}

	// Wait for the external processor stream to close upon timeout expiration.
	select {
	case <-procDone:
	case <-time.After(defaultTestTimeout):
		t.Fatal("Timed out waiting for external processor server to close stream")
	}

	if procCancelErr != context.Canceled {
		t.Fatalf("Processor stream context error is %v, want %v", procCancelErr, context.Canceled)
	}
}

// TestObservabilityMutationsIgnored verifies that in observability mode, any
// mutations returned by the external processor server are completely ignored,
// and the data plane RPC proceeds with the original unmodified headers.
func (s) TestObservabilityMutationsIgnored(t *testing.T) {
	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		for {
			req, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if req.GetRequestHeaders() != nil {
				// Attempt to mutate a request header.
				resp := &v3procservicepb.ProcessingResponse{
					Response: &v3procservicepb.ProcessingResponse_RequestHeaders{
						RequestHeaders: &v3procservicepb.HeadersResponse{
							Response: &v3procservicepb.CommonResponse{
								HeaderMutation: &v3procservicepb.HeaderMutation{
									SetHeaders: []*v3corepb.HeaderValueOption{
										{
											Header: &v3corepb.HeaderValue{
												Key:   "x-req-header-modified",
												Value: "true",
											},
										},
									},
								},
							},
						},
					},
				}
				if err := stream.Send(resp); err != nil {
					return err
				}
			}
		}
	})

	// Start a test stub service.
	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		UnaryCallF: func(ctx context.Context, in *testpb.SimpleRequest) (*testpb.SimpleResponse, error) {
			// Verify that the mutated header was NOT received by the server.
			md, ok := metadata.FromIncomingContext(ctx)
			if !ok {
				return nil, status.Error(codes.InvalidArgument, "missing incoming metadata")
			}
			if len(md.Get("x-req-header-modified")) > 0 {
				return nil, status.Error(codes.FailedPrecondition, "observability mode failed: mutated header was received by backend")
			}
			return &testpb.SimpleResponse{Payload: in.GetPayload()}, nil
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode: v3procfilterpb.ProcessingMode_SEND,
		},
		ObservabilityMode:    true,
		DeferredCloseTimeout: durationpb.New(defaultTestShortTimeout),
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	// Perform the UnaryCall and verify it succeeds.
	_, err = client.UnaryCall(ctx, &testpb.SimpleRequest{Payload: &testpb.Payload{Body: []byte("a")}})
	if err != nil {
		t.Fatalf("UnaryCall() failed: %v", err)
	}
}

// TestObservabilityFailureMode verifies client behavior under various external
// processor stream failure scenarios (deny, allow, and graceful EOF).
func (s) TestObservabilityFailureMode(t *testing.T) {
	tests := []struct {
		name             string
		procErr          error
		failureModeAllow bool
		wantCode         codes.Code
	}{
		{
			name:             "allow_on_processor_error",
			procErr:          status.Error(codes.Internal, "processor stream error"),
			failureModeAllow: true,
			wantCode:         codes.OK,
		},
		{
			name:             "graceful_eof_succeeds_even_when_deny",
			procErr:          nil,
			failureModeAllow: false,
			wantCode:         codes.OK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				if tt.procErr != nil {
					return tt.procErr
				}
				_, err := stream.Recv()
				return err
			})

			stub := stubserver.StartTestService(t, &stubserver.StubServer{
				UnaryCallF: func(_ context.Context, in *testpb.SimpleRequest) (*testpb.SimpleResponse, error) {
					return &testpb.SimpleResponse{Payload: in.GetPayload()}, nil
				},
			})
			defer stub.Stop()

			cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
				ProcessingMode: &v3procfilterpb.ProcessingMode{
					RequestHeaderMode: v3procfilterpb.ProcessingMode_SEND,
				},
				ObservabilityMode:    true,
				FailureModeAllow:     tt.failureModeAllow,
				DeferredCloseTimeout: durationpb.New(defaultTestShortTimeout),
			}, stub.Address)
			if err != nil {
				t.Fatalf("setupTestClient() failed: %v", err)
			}
			defer cc.Close()

			client := testgrpc.NewTestServiceClient(cc)
			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			_, err = client.UnaryCall(ctx, &testpb.SimpleRequest{Payload: &testpb.Payload{Body: []byte("a")}})
			if status.Code(err) != tt.wantCode {
				t.Fatalf("UnaryCall() status code = %v, want %v", status.Code(err), tt.wantCode)
			}
		})
	}
}

// TestObservabilityProcStreamFailDenyUnary verifies that when the external
// processor stream fails immediately with an error (and
// FailureModeAllow=false), a unary RPC to a correctly working stub server
// either succeeds (if the RPC completes before the async extproc error cancels
// the stream) or fails with the error returned by the proc server.
func (s) TestObservabilityProcStreamFailDenyUnary(t *testing.T) {
	extProcAddr, _ := startTestExtProcessor(t, func(v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		return status.Error(codes.Unavailable, "proc server immediate failure")
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		UnaryCallF: func(_ context.Context, in *testpb.SimpleRequest) (*testpb.SimpleResponse, error) {
			return &testpb.SimpleResponse{Payload: in.GetPayload()}, nil
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode: v3procfilterpb.ProcessingMode_SEND,
		},
		ObservabilityMode:    true,
		FailureModeAllow:     false,
		DeferredCloseTimeout: durationpb.New(defaultTestShortTimeout),
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	// Because external processor stream failure is processed asynchronously in
	// ObservabilityMode, the fast unary RPC on the data plane may finish before
	// the background stream cancellation takes effect. Thus, UnaryCall either
	// succeeds (err == nil) or fails with a wrapped extproc error.
	_, err = client.UnaryCall(ctx, &testpb.SimpleRequest{Payload: &testpb.Payload{Body: []byte("a")}})
	if err != nil {
		// Any error originating from the external processor stream (synchronous
		// init or asynchronous stream loop) is wrapped in codes.Internal with an
		// "extproc:" prefix.
		if code := status.Code(err); code != codes.Internal {
			t.Fatalf("UnaryCall() status code = %v, want %v (or nil)", code, codes.Internal)
		}
		if !strings.Contains(err.Error(), "extproc:") {
			t.Fatalf("UnaryCall() returned error %v, want error containing extproc:", err)
		}
	}
}

// TestObservabilityStreamFailDeny verifies that when the external processor
// stream fails abruptly during the request body phase in observability mode
// (with FailureModeAllow=false), a bidirectional streaming RPC fails with an
// internal error originating from the external processor filter.
func (s) TestObservabilityStreamFailDeny(t *testing.T) {
	processFunc := func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive headers and send back.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("got %v, want request headers", req)
		}
		// Fail abruptly with non-EOF error during body phase
		return status.Error(codes.Unavailable, "abrupt stream failure in body phase")
	}

	lisAddr, _ := startTestExtProcessor(t, processFunc)

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			for {
				if _, err := stream.Recv(); err != nil {
					return err
				}
				if err := stream.Send(&testpb.StreamingOutputCallResponse{}); err != nil {
					return err
				}
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode: v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:   v3procfilterpb.ProcessingMode_GRPC,
		},
		FailureModeAllow:     false,
		ObservabilityMode:    true,
		DeferredCloseTimeout: durationpb.New(defaultTestShortTimeout),
	}, stub.Address)
	if err != nil {
		t.Fatalf("failed to dial: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	for {
		if ctx.Err() != nil {
			t.Fatalf("Timed out waiting for stream to return status code Internal")
		}
		stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte("c1")}})
		if _, err := stream.Recv(); err != nil {
			if status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "abrupt stream failure in body phase") {
				t.Fatalf("stream.Recv() status code = %v, want %v (error: %v)", status.Code(err), codes.Internal, err)
			}
			break
		}
	}
}

// TestObservabilityMidStreamFailAllow verifies behavior when an external
// processor disconnects abruptly after receiving the first request body message
// with FailureModeAllow = true. It verifies that all messages pass and the RPC
// works correctly.
func (s) TestObservabilityMidStreamFailAllow(t *testing.T) {
	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive RequestHeaders.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("got %v, want request headers", req)
		}
		// Receive the first RequestBody message.
		req2, err := stream.Recv()
		if err != nil {
			return err
		}
		if req2.GetRequestBody() == nil {
			return fmt.Errorf("got %v, want request body", req2)
		}
		// Abruptly disconnect after the first request body message.
		return status.Error(codes.Unavailable, "abrupt mid-stream disconnect")
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			for {
				in, err := stream.Recv()
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
				if err := stream.Send(&testpb.StreamingOutputCallResponse{Payload: in.GetPayload()}); err != nil {
					return err
				}
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode: v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:   v3procfilterpb.ProcessingMode_GRPC,
		},
		FailureModeAllow:     true,
		ObservabilityMode:    true,
		DeferredCloseTimeout: durationpb.New(defaultTestShortTimeout),
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	const numMessages = 10
	// Send 10 messages, ensure that all SendMsg calls continue to succeed by
	// silently bypassing the processor.
	for i := 0; i < numMessages; i++ {
		req := &testpb.StreamingOutputCallRequest{
			Payload: &testpb.Payload{Body: fmt.Appendf(nil, "msg-%d", i)},
		}
		if err := stream.Send(req); err != nil {
			t.Fatalf("stream.Send() failed unexpectedly with FailureModeAllow=true: %v", err)
		}
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed with FailureModeAllow=true: %v", err)
	}
	// Recv all 10 messages.
	for i := 0; i < numMessages; i++ {
		if _, err := stream.Recv(); err != nil {
			t.Fatalf("stream.Recv() failed unexpectedly with FailureModeAllow=true: %v", err)
		}
	}
}

// TestObservabilityMidStreamFailDeny verifies behavior when an external
// processor disconnects abruptly after receiving the first request body message
// with FailureModeAllow = false. Verifies that the stream encounters an
// Internal status error containing the processor's disconnect error.
func (s) TestObservabilityMidStreamFailDeny(t *testing.T) {
	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive RequestHeaders.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("got %v, want request headers", req)
		}
		// Receive the first RequestBody message.
		req2, err := stream.Recv()
		if err != nil {
			return err
		}
		if req2.GetRequestBody() == nil {
			return fmt.Errorf("got %v, want request body", req2)
		}
		// Abruptly disconnect after the first request body message.
		return status.Error(codes.Unavailable, "abrupt mid-stream disconnect")
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			for {
				in, err := stream.Recv()
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
				if err := stream.Send(&testpb.StreamingOutputCallResponse{Payload: in.GetPayload()}); err != nil {
					return err
				}
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
		FailureModeAllow:     false,
		ObservabilityMode:    true,
		DeferredCloseTimeout: durationpb.New(defaultTestShortTimeout),
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	var gotErr error
	// Continuously send and recv messages until the RPC fails with correct error
	// or the test context times out.
	for {
		if ctx.Err() != nil {
			t.Fatalf("Timed out waiting for stream to fail from processor disconnect: %v", ctx.Err())
		}
		req := &testpb.StreamingOutputCallRequest{
			Payload: &testpb.Payload{Body: []byte("msg")},
		}
		if err := stream.Send(req); err != nil {
			gotErr = err
			break
		}
		if _, err := stream.Recv(); err != nil {
			gotErr = err
			break
		}
	}

	if ctx.Err() != nil {
		t.Fatalf("Timed out waiting for stream to fail from processor disconnect: %v", ctx.Err())
	}
	if gotErr == nil {
		t.Fatalf("Expected error from processor stream failure, got none")
	}
	if code := status.Code(gotErr); code != codes.Internal {
		t.Fatalf("Stream returned status code %v (error: %v), want %v", code, gotErr, codes.Internal)
	}
	wantSubstring := "abrupt mid-stream disconnect"
	if !strings.Contains(gotErr.Error(), wantSubstring) {
		t.Fatalf("Stream returned error %v, want it to contain %q", gotErr, wantSubstring)
	}
}

// TestObservabilityRequestAttributesLifecycle verifies that request attributes
// are sent only in the first client message (RequestHeaders) and are not
// populated in subsequent client messages (RequestBody) or any response
// messages (ResponseHeaders, ResponseBody).
func (s) TestObservabilityRequestAttributesLifecycle(t *testing.T) {
	reqCh := make(chan *v3procservicepb.ProcessingRequest, 6)
	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		defer close(reqCh)
		for {
			req, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			reqCh <- req
		}
	})

	// Start a test stub service.
	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			if _, ok := metadata.FromIncomingContext(stream.Context()); !ok {
				return status.Error(codes.InvalidArgument, "missing incoming metadata")
			}
			if err := stream.SendHeader(metadata.Pairs("x-resp-header-from-server", "present")); err != nil {
				return err
			}
			for {
				in, err := stream.Recv()
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
				if err := stream.Send(&testpb.StreamingOutputCallResponse{
					Payload: &testpb.Payload{Body: in.GetPayload().GetBody()},
				}); err != nil {
					return err
				}
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		RequestAttributes: []string{"request.path"},
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
		ObservabilityMode:    true,
		DeferredCloseTimeout: durationpb.New(defaultTestShortTimeout),
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	// Make the FullDuplexCall and verify it succeeds and returns the echoed payloads.
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	reqMsg := &testpb.StreamingOutputCallRequest{
		Payload: &testpb.Payload{Body: []byte("c1")},
	}
	if err := stream.Send(reqMsg); err != nil {
		t.Fatalf("stream.Send() = %v, want nil", err)
	}

	_, err = stream.Recv()
	if err != nil {
		t.Fatalf("stream.Recv() failed: %v", err)
	}

	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() = %v, want nil", err)
	}
	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() = %v, want EOF", err)
	}

	var reqs []*v3procservicepb.ProcessingRequest
	for req := range reqCh {
		reqs = append(reqs, req)
	}

	if got, want := len(reqs), 6; got != want {
		t.Fatalf("len(reqs) = %v, want %v", got, want)
	}

	// Request headers (attributes present on first client message).
	if got := reqs[0].GetRequestHeaders(); got == nil {
		t.Fatalf("RequestHeaders = nil, want non-nil RequestHeaders")
	}
	attrs := reqs[0].GetAttributes()
	if attrs == nil {
		t.Fatalf("RequestHeaders Attributes = nil, want non-nil Attributes")
	}
	reqStruct, ok := attrs["envoy.filters.http.ext_proc"]
	if !ok || reqStruct == nil {
		t.Fatalf("RequestHeaders Attributes missing key %q", "envoy.filters.http.ext_proc")
	}
	if got, want := reqStruct.GetFields()["request.path"].GetStringValue(), "/grpc.testing.TestService/FullDuplexCall"; got != want {
		t.Fatalf("request.path attribute = %q, want %q", got, want)
	}

	// Request body chunk (attributes absent on subsequent client messages).
	if got := reqs[1].GetRequestBody(); got == nil {
		t.Fatalf("First RequestBody = nil, want non-nil RequestBody")
	}
	if got := reqs[1].GetAttributes(); got != nil {
		t.Fatalf("First RequestBody Attributes = %+v, want nil Attributes", got)
	}

	// Response headers (attributes absent on response messages).
	if got := reqs[2].GetResponseHeaders(); got == nil {
		t.Fatalf("ResponseHeaders = nil, want non-nil ResponseHeaders")
	}
	if got := reqs[2].GetAttributes(); got != nil {
		t.Fatalf("ResponseHeaders Attributes = %+v, want nil Attributes", got)
	}

	// Response body (attributes absent on response messages).
	if got := reqs[3].GetResponseBody(); got == nil {
		t.Fatalf("First ResponseBody = nil, want non-nil ResponseBody")
	}
	if got := reqs[3].GetAttributes(); got != nil {
		t.Fatalf("First ResponseBody Attributes = %+v, want nil Attributes", got)
	}

	// Request body EOF (attributes absent on subsequent client messages).
	if got := reqs[4].GetRequestBody(); got == nil {
		t.Fatalf("RequestBody EOF = nil, want non-nil RequestBody")
	} else if gotEOS, wantEOS := got.GetEndOfStreamWithoutMessage(), true; gotEOS != wantEOS {
		t.Fatalf("RequestBody EndOfStreamWithoutMessage = %v, want %v", gotEOS, wantEOS)
	}
	if got := reqs[4].GetAttributes(); got != nil {
		t.Fatalf("RequestBody EOF Attributes = %+v, want nil Attributes", got)
	}

	// Response trailers (attributes absent on response messages).
	if got := reqs[5].GetResponseTrailers(); got == nil {
		t.Fatalf("ResponseTrailers = nil, want non-nil ResponseTrailers")
	}
	if got := reqs[5].GetAttributes(); got != nil {
		t.Fatalf("ResponseTrailers Attributes = %+v, want nil Attributes", got)
	}
}

// TestObservabilityTrailersOnly verifies that when the backend service returns
// a trailers-only response (metadata in trailers without sending headers or body),
// the ExtProc filter sends ResponseHeaders with EndOfStream=true containing the
// trailer metadata.
func (s) TestObservabilityTrailersOnly(t *testing.T) {
	reqCh := make(chan *v3procservicepb.ProcessingRequest, 1)

	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		defer close(reqCh)
		req, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		reqCh <- req
		return nil
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			// Wait for client request message before failing.
			_, err := stream.Recv()
			if err != nil {
				return err
			}
			// Return abort error immediately to trigger Trailers-Only
			return status.Error(codes.Aborted, "intentional backend failure")
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			ResponseHeaderMode: v3procfilterpb.ProcessingMode_SEND,
		},
		ObservabilityMode:    true,
		DeferredCloseTimeout: durationpb.New(defaultTestShortTimeout),
	}, stub.Address)
	if err != nil {
		t.Fatalf("failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send request message c1 to trigger the server handler.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte("c1")}}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}

	// Recv should return Aborted (trailers-only)
	_, err = stream.Recv()
	if status.Code(err) != codes.Aborted {
		t.Fatalf("stream.Recv() returned error: %v, want Aborted", err)
	}

	select {
	case req := <-reqCh:
		if got := req.GetResponseHeaders(); got == nil {
			t.Fatalf("ResponseHeaders = nil, want non-nil ResponseHeaders")
		} else if got.GetEndOfStream() != true {
			t.Fatal("GetResponseHeaders().GetEndOfStream() = false, want true")
		}
	case <-ctx.Done():
		t.Fatal("Timed out waiting for external processor server to receive response headers")
	}

	// Verify that calling Header() on a trailers-only stream returns nil, nil to
	// be consistent with non-extproc streams.
	if headerMetadata, err := stream.Header(); err != nil || headerMetadata != nil {
		t.Fatalf("stream.Header() = (%v, %v), want (nil, nil)", headerMetadata, err)
	}

	// Verify response trailers were received from backend.
	if trailerMetadata := stream.Trailer(); trailerMetadata == nil {
		t.Fatalf("stream.Trailer() = nil, want metadata")
	}
}

// overrideTimeForMetricsTesting overrides internal time functions to return a
// deterministic duration for metrics tests, validating start timestamps.
func overrideTimeForMetricsTesting(t *testing.T) {
	t.Helper()
	origNow, origSince := internal.TimeNowFunc, internal.TimeSinceFunc
	// A mutex is required because TimeNowFunc and TimeSinceFunc may be called
	// concurrently from different stream goroutines, and time.Time is a
	// multi-word struct that is not safe for concurrent reads and writes.
	var mu sync.Mutex
	curTime := time.Unix(1000, 0)
	step := 125 * time.Millisecond

	// TimeNowFunc returns the current fake time without advancing it, ensuring
	// that any start timestamp captured during a stream phase is recorded as
	// curTime.
	internal.TimeNowFunc = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curTime
	}

	// TimeSinceFunc advances curTime by step relative to the provided start
	// timestamp and returns curTime.Sub(start). This validates that the correct
	// start timestamp was passed while returning a deterministic duration (step).
	internal.TimeSinceFunc = func(start time.Time) time.Duration {
		mu.Lock()
		defer mu.Unlock()
		curTime = start.Add(step)
		return curTime.Sub(start)
	}
	t.Cleanup(func() {
		internal.TimeNowFunc, internal.TimeSinceFunc = origNow, origSince
	})
}

// TestUnaryMetrics tests the client-side ext_proc metrics for a Unary RPC in
// both normal mode and observability mode. It verifies that all 4 duration
// metrics are recorded with the correct labels and that their values match
// the expected duration.
func (s) TestUnaryMetrics(t *testing.T) {
	const wantDurationSeconds = 0.125
	overrideTimeForMetricsTesting(t)

	tests := []struct {
		name              string
		observabilityMode bool
	}{
		{
			name:              "normal_mode",
			observabilityMode: false,
		},
		{
			name:              "observability_mode",
			observabilityMode: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				for {
					req, err := stream.Recv()
					if err == io.EOF {
						return nil
					}
					if err != nil {
						return err
					}

					if tc.observabilityMode {
						continue
					}

					var resp *v3procservicepb.ProcessingResponse
					switch {
					case req.GetRequestHeaders() != nil:
						resp = requestHeadersResponse(nil, nil)
					case req.GetRequestBody() != nil:
						body := req.GetRequestBody().GetBody()
						if req.GetRequestBody().GetEndOfStreamWithoutMessage() || req.GetRequestBody().GetEndOfStream() {
							resp = requestBodyResponseWithEOS(body, true)
							break
						}
						resp = requestBodyResponse(body)
					case req.GetResponseHeaders() != nil:
						resp = responseHeadersResponse(nil, nil)
					case req.GetResponseBody() != nil:
						resp = responseBodyResponse(req.GetResponseBody().GetBody())
					case req.GetResponseTrailers() != nil:
						resp = responseTrailersResponse(nil, nil)
					}
					if err := stream.Send(resp); err != nil {
						return err
					}
				}
			})

			// Start a test stub service.
			stub := stubserver.StartTestService(t, &stubserver.StubServer{
				UnaryCallF: func(_ context.Context, in *testpb.SimpleRequest) (*testpb.SimpleResponse, error) {
					return &testpb.SimpleResponse{Payload: in.GetPayload()}, nil
				},
			})
			defer stub.Stop()

			const serviceName = "test-service"
			tmr := stats.NewTestMetricsRecorder()
			grpcTarget := "xds:///" + serviceName
			cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
				ProcessingMode: &v3procfilterpb.ProcessingMode{
					RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
					RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
					ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
					ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
					ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
				},
				ObservabilityMode:    tc.observabilityMode,
				DeferredCloseTimeout: durationpb.New(defaultTestShortTimeout),
			}, stub.Address, grpc.WithStatsHandler(tmr))
			if err != nil {
				t.Fatalf("setupTestClient() failed: %v", err)
			}
			defer cc.Close()

			client := testgrpc.NewTestServiceClient(cc)
			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			reqMsg := &testpb.SimpleRequest{Payload: &testpb.Payload{Body: []byte("hello")}}
			if _, err = client.UnaryCall(ctx, reqMsg); err != nil {
				t.Fatalf("UnaryCall() failed: %v", err)
			}

			// Verify values in the map.
			if got, _ := tmr.Metric("grpc.client_ext_proc.client_headers_duration"); got != wantDurationSeconds {
				t.Fatalf("Unexpected data for metric %v, got: %v, want: %v", "grpc.client_ext_proc.client_headers_duration", got, wantDurationSeconds)
			}
			if got, _ := tmr.Metric("grpc.client_ext_proc.server_headers_duration"); got != wantDurationSeconds {
				t.Fatalf("Unexpected data for metric %v, got: %v, want: %v", "grpc.client_ext_proc.server_headers_duration", got, wantDurationSeconds)
			}
			if got, _ := tmr.Metric("grpc.client_ext_proc.client_half_close_duration"); got != wantDurationSeconds {
				t.Fatalf("Unexpected data for metric %v, got: %v, want: %v", "grpc.client_ext_proc.client_half_close_duration", got, wantDurationSeconds)
			}
			if got, _ := tmr.Metric("grpc.client_ext_proc.server_trailers_duration"); got != wantDurationSeconds {
				t.Fatalf("Unexpected data for metric %v, got: %v, want: %v", "grpc.client_ext_proc.server_trailers_duration", got, wantDurationSeconds)
			}

			// Verify labels for the last metric (server_trailers_duration) from the
			// channel. Since it is recorded last, it should be the one remaining in
			// the channel.
			md, err := tmr.ReadFloat64Histo(ctx)
			if err != nil {
				t.Fatalf("Failed to read last metric from channel: %v", err)
			}
			verifyMetric(t, md, "grpc.client_ext_proc.server_trailers_duration", grpcTarget, wantDurationSeconds)
		})
	}
}

// TestStreamingMetrics tests the client-side ext_proc metrics for a Streaming
// RPC in both normal mode and observability mode. It verifies that all 4
// duration metrics are recorded synchronously step-by-step with the correct
// labels and that their values match the expected duration.
func (s) TestStreamingMetrics(t *testing.T) {
	const wantDurationSeconds = 0.125
	overrideTimeForMetricsTesting(t)

	tests := []struct {
		name              string
		observabilityMode bool
	}{
		{
			name:              "normal_mode",
			observabilityMode: false,
		},
		{
			name:              "observability_mode",
			observabilityMode: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				for {
					req, err := stream.Recv()
					if err == io.EOF {
						return nil
					}
					if err != nil {
						return err
					}

					if tc.observabilityMode {
						continue
					}

					var resp *v3procservicepb.ProcessingResponse
					switch {
					case req.GetRequestHeaders() != nil:
						resp = requestHeadersResponse(nil, nil)
					case req.GetRequestBody() != nil:
						body := req.GetRequestBody().GetBody()
						if req.GetRequestBody().GetEndOfStreamWithoutMessage() || req.GetRequestBody().GetEndOfStream() {
							resp = requestBodyResponseWithEOS(body, true)
							break
						}
						resp = requestBodyResponse(body)
					case req.GetResponseHeaders() != nil:
						resp = responseHeadersResponse(nil, nil)
					case req.GetResponseBody() != nil:
						resp = responseBodyResponse(req.GetResponseBody().GetBody())
					case req.GetResponseTrailers() != nil:
						resp = responseTrailersResponse(nil, nil)
					}
					if err := stream.Send(resp); err != nil {
						return err
					}
				}
			})

			// Start a test stub service.
			stub := stubserver.StartTestService(t, &stubserver.StubServer{
				FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
					if err := stream.SendHeader(metadata.Pairs("x-resp-header-from-server", "present")); err != nil {
						return err
					}
					for {
						in, err := stream.Recv()
						if err == io.EOF {
							return nil
						}
						if err != nil {
							return err
						}
						if err := stream.Send(&testpb.StreamingOutputCallResponse{
							Payload: &testpb.Payload{Body: in.GetPayload().GetBody()},
						}); err != nil {
							return err
						}
					}
				},
			})
			defer stub.Stop()

			const serviceName = "test-service"
			tmr := stats.NewTestMetricsRecorder()
			grpcTarget := "xds:///" + serviceName
			cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
				ProcessingMode: &v3procfilterpb.ProcessingMode{
					RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
					RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
					ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
					ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
					ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
				},
				ObservabilityMode:    tc.observabilityMode,
				DeferredCloseTimeout: durationpb.New(defaultTestShortTimeout),
			}, stub.Address, grpc.WithStatsHandler(tmr))
			if err != nil {
				t.Fatalf("setupTestClient() failed: %v", err)
			}
			defer cc.Close()

			client := testgrpc.NewTestServiceClient(cc)
			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			stream, err := client.FullDuplexCall(ctx)
			if err != nil {
				t.Fatalf("FullDuplexCall() failed: %v", err)
			}

			// Verify client_headers_duration (recorded during NewStream).
			md, err := tmr.ReadFloat64Histo(ctx)
			if err != nil {
				t.Fatalf("Failed to read client_headers_duration: %v", err)
			}
			verifyMetric(t, md, "grpc.client_ext_proc.client_headers_duration", grpcTarget, wantDurationSeconds)

			// Send one message and receive reply.
			reqMsg := &testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte("hello")}}
			if err := stream.Send(reqMsg); err != nil {
				t.Fatalf("stream.Send() failed: %v", err)
			}
			if _, err = stream.Recv(); err != nil {
				t.Fatalf("stream.Recv() failed: %v", err)
			}

			// Verify server_headers_duration (recorded during first Recv).
			md, err = tmr.ReadFloat64Histo(ctx)
			if err != nil {
				t.Fatalf("Failed to read server_headers_duration: %v", err)
			}
			verifyMetric(t, md, "grpc.client_ext_proc.server_headers_duration", grpcTarget, wantDurationSeconds)

			// Close send.
			if err := stream.CloseSend(); err != nil {
				t.Fatalf("stream.CloseSend() failed: %v", err)
			}

			// Verify client_half_close_duration (recorded during CloseSend).
			md, err = tmr.ReadFloat64Histo(ctx)
			if err != nil {
				t.Fatalf("Failed to read client_half_close_duration: %v", err)
			}
			verifyMetric(t, md, "grpc.client_ext_proc.client_half_close_duration", grpcTarget, wantDurationSeconds)

			// Receive EOF.
			if _, err := stream.Recv(); err != io.EOF {
				t.Fatalf("stream.Recv() returned error: %v, want EOF", err)
			}

			// Verify server_trailers_duration (recorded when Recv returns EOF).
			md, err = tmr.ReadFloat64Histo(ctx)
			if err != nil {
				t.Fatalf("Failed to read server_trailers_duration: %v", err)
			}
			verifyMetric(t, md, "grpc.client_ext_proc.server_trailers_duration", grpcTarget, wantDurationSeconds)
		})
	}
}

// verifyMetric is a helper function that asserts the properties of a recorded
// metric. It verifies the metric name, labels (grpc.target), and that the
// recorded duration matches wantDuration.
func verifyMetric(t *testing.T, md stats.MetricsData, wantName string, wantTarget string, wantDuration float64) {
	t.Helper()
	if md.Handle.Name != wantName {
		t.Fatalf("Got metric %s, want %s", md.Handle.Name, wantName)
	}
	labels := make(map[string]string)
	for i, k := range md.LabelKeys {
		if i < len(md.LabelVals) {
			labels[k] = md.LabelVals[i]
		}
	}
	if gotTarget := labels["grpc.target"]; gotTarget != wantTarget {
		t.Fatalf("Metric %s: grpc.target label = %q, want %q", wantName, gotTarget, wantTarget)
	}
	if md.FloatIncr != wantDuration {
		t.Fatalf("Unexpected data for metric %v, got: %v, want: %v", wantName, md.FloatIncr, wantDuration)
	}
}

// TestExtProcChannelRetention verifies that the refcounted external processor
// channel remains open while an external processor RPC (Process) is still in
// flight—even after the dataplane RPC has completed and its channel is closed.
// Only when the external processor RPC finishes does its OnFinish CallOption
// drop the reference count to 0 and close the external processor channel.
func (s) TestExtProcChannelRetention(t *testing.T) {
	tests := []struct {
		name              string
		observabilityMode bool
	}{
		{
			name:              "observability_mode_disabled",
			observabilityMode: false,
		},
		{
			name:              "observability_mode_enabled",
			observabilityMode: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			blockChan := make(chan struct{})
			processFunc := func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				// Receive response header and respond with no mutations.
				req, err := stream.Recv()
				if err != nil {
					return err
				}
				if req.GetRequestHeaders() == nil {
					return fmt.Errorf("proc server got %v, want response headers", req)
				}
				if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
					return err
				}
				// Receive response trailers and respond with no mutations.
				req, err = stream.Recv()
				if err != nil {
					return err
				}
				if req.GetResponseTrailers() == nil {
					return fmt.Errorf("proc server got %v, want response trailers", req)
				}
				if err := stream.Send(responseTrailersResponse(nil, nil)); err != nil {
					return err
				}
				// Block here so that the external processor RPC remains open after
				// the dataplane RPC completes.
				select {
				case <-blockChan:
				case <-stream.Context().Done():
				}
				return nil
			}
			extProcAddr, _ := startTestExtProcessor(t, processFunc)

			closeChan := make(chan struct{})

			// Override CreateExtProcChannel to signal when the channel is closed.
			origCreate := internal.CreateExtProcChannel
			internal.CreateExtProcChannel = func(cfg *grpcservice.Config) (grpc.ClientConnInterface, func(), error) {
				cc, err := grpc.NewClient(cfg.TargetURI, grpc.WithTransportCredentials(insecure.NewCredentials()))
				if err != nil {
					return nil, nil, err
				}
				closeFunc := func() {
					close(closeChan)
					cc.Close()
				}
				return cc, closeFunc, nil
			}
			defer func() { internal.CreateExtProcChannel = origCreate }()

			stub := stubserver.StartTestService(t, nil)
			defer stub.Stop()

			cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
				ProcessingMode: &v3procfilterpb.ProcessingMode{
					RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
					ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
					ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
				},
				FailureModeAllow:  false,
				ObservabilityMode: test.observabilityMode,
			}, stub.Address)
			if err != nil {
				t.Fatalf("Failed to dial: %v", err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			client := testgrpc.NewTestServiceClient(cc)
			if _, err := client.EmptyCall(ctx, &testpb.Empty{}); err != nil {
				t.Fatalf("EmptyCall() failed: %v", err)
			}

			// The dataplane RPC has completed. Now close the client channel so that
			// interceptor.Close() is called.
			cc.Close()

			// Verify that the external processor channel has NOT been closed yet, because
			// the Process RPC is still blocked in processFunc.
			select {
			case <-closeChan:
				t.Fatalf("Extproc channel closed before Process RPC completed")
			case <-time.After(defaultTestShortTimeout):
			}

			// Unblock processFunc so that the Process RPC completes and invokes its
			// OnFinish CallOption callback.
			close(blockChan)

			// Verify that the extproc channel is now closed.
			select {
			case <-closeChan:
			case <-time.After(defaultTestTimeout):
				t.Fatalf("Timeout waiting for extproc channel to close after Process RPC completed")
			}
		})
	}
}

// TestExtProcChannelRetention_XDSConfigUpdate verifies that when an xDS config
// update changes the external processor configuration to refer to a different
// gRPC service (thereby closing the old interceptor), the old external
// processor channel remains open until any ongoing RPCs on that old channel
// have completed.
func (s) TestExtProcChannelRetention_XDSConfigUpdate(t *testing.T) {
	processFunc := func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive response header and respond with no mutations.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("proc server got %v, want response headers", req)
		}
		if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
			return err
		}
		// Receive response trailers and respond with no mutations.
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseTrailers() == nil {
			return fmt.Errorf("proc server got %v, want response trailers", req)
		}
		if err := stream.Send(responseTrailersResponse(nil, nil)); err != nil {
			return err
		}
		return nil
	}

	tests := []struct {
		name              string
		observabilityMode bool
	}{
		{
			name:              "observability_mode_disabled",
			observabilityMode: false,
		},
		{
			name:              "observability_mode_enabled",
			observabilityMode: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			extProcAddr1, _ := startTestExtProcessor(t, processFunc)
			extProcAddr2, _ := startTestExtProcessor(t, processFunc)

			closeChan := make(chan string, 1)

			// Override CreateExtProcChannel to signal when a channel is closed and
			// dial to correct proc server.
			origCreate := internal.CreateExtProcChannel
			internal.CreateExtProcChannel = func(cfg *grpcservice.Config) (grpc.ClientConnInterface, func(), error) {
				cc, err := grpc.NewClient(cfg.TargetURI, grpc.WithTransportCredentials(insecure.NewCredentials()))
				if err != nil {
					return nil, nil, err
				}
				closeFunc := func() {
					closeChan <- cfg.TargetURI
					cc.Close()
				}
				return cc, closeFunc, nil
			}
			defer func() { internal.CreateExtProcChannel = origCreate }()

			blockChan := make(chan struct{})
			enteredChan := make(chan struct{})
			// EmptyCallF is expected to block until the test unblocks it (by
			// closing blockChan), while UnaryCallF completes immediately.
			stub := stubserver.StartTestService(t, &stubserver.StubServer{
				EmptyCallF: func(ctx context.Context, _ *testpb.Empty) (*testpb.Empty, error) {
					close(enteredChan)
					select {
					case <-blockChan:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					return &testpb.Empty{}, nil
				},
				UnaryCallF: func(context.Context, *testpb.SimpleRequest) (*testpb.SimpleResponse, error) {
					return &testpb.SimpleResponse{}, nil
				},
			})
			defer stub.Stop()

			managementServer, nodeID, _, xdsResolver := setup.ManagementServerAndResolver(t)
			const serviceName = "test-service"

			updateExtProc := func(extProcAddr string) {
				resources := e2e.DefaultClientResources(e2e.ResourceParams{
					DialTarget: serviceName,
					NodeID:     nodeID,
					Host:       "localhost",
					Port:       testutils.ParsePort(t, stub.Address),
					SecLevel:   e2e.SecurityLevelNone,
				})
				hcm := new(v3httppb.HttpConnectionManager)
				apiListener := resources.Listeners[0].GetApiListener().GetApiListener()
				if err := apiListener.UnmarshalTo(hcm); err != nil {
					t.Fatalf("Failed to unmarshal apiListener: %v", err)
				}
				extProcConfig := &v3procfilterpb.ExternalProcessor{
					ProcessingMode: &v3procfilterpb.ProcessingMode{
						RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
						ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
						ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
					},
					FailureModeAllow:  false,
					ObservabilityMode: test.observabilityMode,
					GrpcService: &v3corepb.GrpcService{
						TargetSpecifier: &v3corepb.GrpcService_GoogleGrpc_{
							GoogleGrpc: &v3corepb.GrpcService_GoogleGrpc{
								TargetUri:                extProcAddr,
								ChannelCredentialsPlugin: []*anypb.Any{{TypeUrl: insecureCredsTypeURL}},
							},
						},
					},
				}
				hcm.HttpFilters = append([]*v3httppb.HttpFilter{e2e.HTTPFilter("extproc", extProcConfig)}, hcm.HttpFilters...)
				hcmAny := testutils.MarshalAny(t, hcm)
				resources.Listeners[0].ApiListener.ApiListener = hcmAny
				resources.Listeners[0].FilterChains[0].Filters[0].ConfigType = &v3listenerpb.Filter_TypedConfig{TypedConfig: hcmAny}

				ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
				defer cancel()
				if err := managementServer.Update(ctx, resources); err != nil {
					t.Fatalf("Failed to update management server: %v", err)
				}
			}

			// Configure initial xDS resource pointing to extproc server 1.
			updateExtProc(extProcAddr1)

			dialOpts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithResolvers(xdsResolver)}
			cc, err := grpc.NewClient("xds:///"+serviceName, dialOpts...)
			if err != nil {
				t.Fatalf("Failed to dial: %v", err)
			}
			defer cc.Close()

			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			client := testgrpc.NewTestServiceClient(cc)

			errChan := make(chan error, 1)
			// Make the first RPC using extproc server 1 in a background goroutine.
			// The RPC remains in flight because the backend is blocked on blockChan.
			go func() {
				_, err := client.EmptyCall(ctx, &testpb.Empty{})
				errChan <- err
			}()

			<-enteredChan

			// Verify that no proc channel has closed yet because the first RPC has
			// not completed.
			select {
			case addr := <-closeChan:
				t.Fatalf("Unexpected close of extproc channel %s", addr)
			case <-time.After(defaultTestShortTimeout):
			}

			// Send an xDS config update changing the external processor to server 2.
			// This will close the old interceptor for server 1.
			updateExtProc(extProcAddr2)

			// Make a second RPC and verify that it succeeds.
			if _, err := client.UnaryCall(ctx, &testpb.SimpleRequest{}); err != nil {
				t.Fatalf("UnaryCall() failed: %v", err)
			}

			// Verify that the first extproc channel is still not closed because the
			// first RPC on that channel has not completed yet.
			select {
			case addr := <-closeChan:
				t.Fatalf("Unexpected close of extproc channel %s while first RPC is in flight", addr)
			case <-time.After(defaultTestShortTimeout):
			}

			// Unblock the first RPC so that it completes and invokes OnFinish.
			close(blockChan)

			// Wait for the first RPC to complete.
			select {
			case err := <-errChan:
				if err != nil {
					t.Errorf("First EmptyCall() failed: %v", err)
				}
			case <-time.After(defaultTestTimeout):
				t.Fatalf("Timeout waiting for first RPC to complete")
			}
			// Verify that proc channel 1 is now closed.
			select {
			case addr := <-closeChan:
				if addr != extProcAddr1 {
					t.Fatalf("Closed extproc channel = %s, want %s", addr, extProcAddr1)
				}
			case <-time.After(defaultTestTimeout):
				t.Fatalf("Timeout waiting for extproc channel to close after RPC completed")
			}
		})
	}
}

// TestExtProcChannelRetention_UnaryRPC verifies that when ext proc is
// configured for a unary RPC and the RPC fails after successfully establishing
// the dataplane stream but before invoking any Send/Recv functions on it, the
// channel is closed on failure.
func (s) TestExtProcChannelRetention_UnaryRPC(t *testing.T) {
	tests := []struct {
		name              string
		observabilityMode bool
	}{
		{
			name:              "observability_mode_disabled",
			observabilityMode: false,
		},
		{
			name:              "observability_mode_enabled",
			observabilityMode: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			extProcAddr, _ := startTestExtProcessor(t, func(v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				return status.Error(codes.Unavailable, "proc server immediate failure")
			})

			closeChan := make(chan struct{})

			// Override CreateExtProcChannel to signal when the channel is closed.
			origCreate := internal.CreateExtProcChannel
			internal.CreateExtProcChannel = func(cfg *grpcservice.Config) (grpc.ClientConnInterface, func(), error) {
				cc, err := grpc.NewClient(cfg.TargetURI, grpc.WithTransportCredentials(insecure.NewCredentials()))
				if err != nil {
					return nil, nil, err
				}
				closeFunc := func() {
					close(closeChan)
					cc.Close()
				}
				return cc, closeFunc, nil
			}
			defer func() { internal.CreateExtProcChannel = origCreate }()

			stub := stubserver.StartTestService(t, &stubserver.StubServer{
				EmptyCallF: func(context.Context, *testpb.Empty) (*testpb.Empty, error) {
					return &testpb.Empty{}, nil
				},
			})
			defer stub.Stop()

			cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
				ProcessingMode: &v3procfilterpb.ProcessingMode{
					RequestHeaderMode:   v3procfilterpb.ProcessingMode_SKIP,
					ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
					RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
					ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
					ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
				},
				FailureModeAllow:  false,
				ObservabilityMode: test.observabilityMode,
			}, stub.Address)
			if err != nil {
				t.Fatalf("Failed to dial: %v", err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			// Expect the unary RPC to fail because the proc server fails immediately.
			client := testgrpc.NewTestServiceClient(cc)
			// Do not check the error because for observability mode, in some cases
			// the RPC could succeed before the proc server has a chance to fail the
			// RPC. But in that case too, the interceptor should be closed.
			client.EmptyCall(ctx, &testpb.Empty{})
			// Close the client channel so that interceptor.Close() is called.
			cc.Close()

			// Verify that the extproc channel is closed.
			select {
			case <-closeChan:
			case <-time.After(defaultTestTimeout):
				t.Fatalf("Timeout waiting for extproc channel to close after interceptor is closed")
			}
		})
	}
}

// TestFlowControl_DownstreamToSidestream_OverdraftAndUnblock tests the scenario
// where downstream client request messages overdraft the initial downstream to
// sidestream flow control window. Verifies that the initial FlowControlInit is
// sent on the first message, subsequent client sends block while the window is
// depleted, and unblock once a ServerWindowUpdate is delivered by the external
// processor.
func (s) TestFlowControl_DownstreamToSidestream_OverdraftAndUnblock(t *testing.T) {
	const defaultWindowSize = 100
	overrideDefaultFlowControlWindow(t, defaultWindowSize)

	sendWindowUpdate := make(chan struct{})

	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive request header and respond with no mutations.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("expected request headers, got %v", req)
		}
		if req.GetFlowControlInit() == nil || req.GetFlowControlInit().GetInitialWindowDownstreamToSidestream() != defaultWindowSize {
			return fmt.Errorf("expected initial flow control window %v, got %v", defaultWindowSize, req.GetFlowControlInit())
		}
		if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
			return err
		}

		// Receive first large message (120 bytes, overdrafts 100 window).
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestBody() == nil {
			return fmt.Errorf("expected request body, got %v", req)
		}
		if err := stream.Send(requestBodyResponse(nil)); err != nil {
			return err
		}

		// Wait for signal from test to send window update.
		<-sendWindowUpdate
		if err := stream.Send(serverWindowUpdateResponse(150, 0)); err != nil {
			return err
		}

		// Receive second message (unblocked after window update).
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestBody() == nil {
			return fmt.Errorf("expected request body, got %v", req)
		}
		if err := stream.Send(requestBodyResponse(nil)); err != nil {
			return err
		}

		// Receive CloseSend message.
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestBody() == nil || !req.GetRequestBody().GetEndOfStreamWithoutMessage() {
			return fmt.Errorf("expected request body with end of stream without message, got %v", req)
		}
		if err := stream.Send(requestBodyResponseWithEOS(nil, true)); err != nil {
			return err
		}
		return nil
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			for {
				in, err := stream.Recv()
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
				if err := stream.Send(&testpb.StreamingOutputCallResponse{
					Payload: &testpb.Payload{Body: in.GetPayload().GetBody()},
				}); err != nil {
					return err
				}
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_NONE,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SKIP,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send first message of size 120 bytes (overdrafts defaultWindowSize 100).
	largePayload := make([]byte, 120)
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: largePayload}}); err != nil {
		t.Fatalf("stream.Send(largePayload) failed: %v", err)
	}

	// Send second message in background goroutine (must block because window <=
	// 0).
	sendDone := make(chan error, 1)
	go func() {
		sendDone <- stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte("second-message")}})
	}()

	// Verify second message does NOT complete within short timeout because window
	// <= 0.
	select {
	case <-sendDone:
		t.Fatalf("Second message was sent even though window was negative")
	case <-time.After(defaultTestShortTimeout):
	}

	// Trigger window update on processor stream.
	close(sendWindowUpdate)

	// Verify second message now successfully unblocks.
	select {
	case err := <-sendDone:
		if err != nil {
			t.Fatalf("stream.Send() failed: %v", err)
		}
	case <-time.After(defaultTestTimeout):
		t.Fatalf("Timed out waiting for second message after window update")
	}

	// CloseSend and verify completion.
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}
	for {
		_, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("stream.Recv() failed: %v", err)
		}
	}
}

// TestFlowControl_DownstreamToSidestream_PartialWindowUpdate tests the scenario
// where a partial window increment is received while the downstream to
// sidestream window is overdrafted. Verifies that the client remains blocked
// while the cumulative window quota remains <= 0, and unblocks only after a
// subsequent window update restores a positive window size.
func (s) TestFlowControl_DownstreamToSidestream_PartialWindowUpdate(t *testing.T) {
	const defaultWindowSize = 100
	overrideDefaultFlowControlWindow(t, defaultWindowSize)

	sendPartialUpdate := make(chan struct{})
	sendFinalUpdate := make(chan struct{})

	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive request header and respond with no mutations.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("expected request headers, got %v", req)
		}
		if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
			return err
		}

		// Receive first large message (120 bytes, overdrafts 100 window).
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestBody() == nil {
			return fmt.Errorf("expected request body, got %v", req)
		}
		if err := stream.Send(requestBodyResponse(nil)); err != nil {
			return err
		}

		// Partial window update (+10 bytes, window remains negative at -10).
		<-sendPartialUpdate
		if err := stream.Send(serverWindowUpdateResponse(10, 0)); err != nil {
			return err
		}

		// Final window update (+50 bytes, window becomes positive at +40).
		<-sendFinalUpdate
		if err := stream.Send(serverWindowUpdateResponse(50, 0)); err != nil {
			return err
		}

		// Receive and echo back the second request message.
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestBody() == nil {
			return fmt.Errorf("expected request body, got %v", req)
		}
		if err := stream.Send(requestBodyResponse(nil)); err != nil {
			return err
		}

		// Receive and echo back the close-send message.
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestBody() == nil || !req.GetRequestBody().GetEndOfStreamWithoutMessage() {
			return fmt.Errorf("expected request body with end of stream without message, got %v", req)
		}
		if err := stream.Send(requestBodyResponseWithEOS(nil, true)); err != nil {
			return err
		}
		return nil
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			for {
				in, err := stream.Recv()
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
				if err := stream.Send(&testpb.StreamingOutputCallResponse{
					Payload: &testpb.Payload{Body: in.GetPayload().GetBody()},
				}); err != nil {
					return err
				}
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_NONE,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SKIP,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send first message of 120 bytes (overdrafts 100 window).
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: make([]byte, 120)}}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}

	// Send second message in background goroutine (must block).
	sendDone := make(chan error, 1)
	go func() {
		sendDone <- stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte("second-message")}})
	}()

	// Send should be blocked since the flow control window is negative.
	select {
	case <-sendDone:
		t.Fatalf("Message sent unexpectedly when flow control window is negative")
	case <-time.After(defaultTestShortTimeout):
	}

	// Deliver partial update (+10). Send must remain blocked.
	close(sendPartialUpdate)
	select {
	case <-sendDone:
		t.Fatalf("Message sent unexpectedly when flow control window is negative")
	case <-time.After(defaultTestShortTimeout):
	}

	// Deliver final update (+50). Send must unblock.
	close(sendFinalUpdate)
	select {
	case err := <-sendDone:
		if err != nil {
			t.Fatalf("stream.Send() failed after final window update: %v", err)
		}
	case <-time.After(defaultTestTimeout):
		t.Fatalf("Timed out waiting for second message after final window update")
	}

	// CloseSend and verify completion.
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}
	for {
		_, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("stream.Recv() failed: %v", err)
		}
	}
}

// TestFlowControl_DownstreamToSidestream_BypassUnblocks tests the scenario
// where bypass is triggered while a downstream send is blocked
// on window depletion. Verifies that the blocked send immediately unblocks and
// subsequent messages bypass the external processor directly to the data plane
// server.
func (s) TestFlowControl_DownstreamToSidestream_BypassUnblocks(t *testing.T) {
	const defaultWindowSize = 100
	overrideDefaultFlowControlWindow(t, defaultWindowSize)

	sendDrain := make(chan struct{})

	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive request header and respond with no mutations.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("expected request headers, got %v", req)
		}
		if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
			return err
		}

		// First large message
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestBody() == nil {
			return fmt.Errorf("expected request body, got %v", req)
		}
		if err := stream.Send(requestBodyResponse(req.GetRequestBody().GetBody())); err != nil {
			return err
		}

		// Wait for signal to trigger bypass via RequestDrainRequests: true
		<-sendDrain
		if err := stream.Send(&v3procservicepb.ProcessingResponse{RequestDrainRequests: true}); err != nil {
			return err
		}
		for {
			resp, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if !resp.GetRequestBody().GetDrainComplete() {
				continue
			}
			if err := stream.Send(requestBodyDrainCompleteResponse()); err != nil {
				return err
			}
		}
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			for {
				in, err := stream.Recv()
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
				if err := stream.Send(&testpb.StreamingOutputCallResponse{
					Payload: &testpb.Payload{Body: in.GetPayload().GetBody()},
				}); err != nil {
					return err
				}
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_NONE,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SKIP,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send first message of size 120 bytes (overdrafts 100 window).
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: make([]byte, 120)}}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}

	// Send second message in background goroutine (must block).
	sendDone := make(chan error, 1)
	go func() {
		sendDone <- stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte("second-message")}})
	}()

	// Send should be blocked since the flow control window is negative.
	select {
	case <-sendDone:
		t.Fatalf("Message sent unexpectedly when flow control window is negative")
	case <-time.After(defaultTestShortTimeout):
	}

	// Trigger bypass.
	close(sendDrain)

	// Verify second message unblocks.
	select {
	case err := <-sendDone:
		if err != nil {
			t.Fatalf("stream.Send() failed after bypass: %v", err)
		}
	case <-time.After(defaultTestTimeout):
		t.Fatalf("Timed out waiting for second message after bypass")
	}

	// CloseSend and verify completion.
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}
	for {
		_, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("stream.Recv() failed: %v", err)
		}
	}
}

// TestFlowControl_DownstreamToSidestream_EndOfStreamUnblocks tests the scenario
// where the external processor ends the request direction with end_of_stream
// while a downstream send is blocked on window depletion. Verifies that the
// blocked send unblocks, its message is discarded, and the RPC completes
// normally.
func (s) TestFlowControl_DownstreamToSidestream_EndOfStreamUnblocks(t *testing.T) {
	const defaultWindowSize = 100
	overrideDefaultFlowControlWindow(t, defaultWindowSize)

	sendEndOfStream := make(chan struct{})

	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive request header and respond with no mutations.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("proc server got %v, want RequestHeaders", req)
		}
		if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
			return err
		}

		// First large message
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestBody() == nil {
			return fmt.Errorf("proc server got %v, want RequestBody", req)
		}

		// Wait for signal to end the request direction by echoing the first
		// message with end_of_stream set, without granting more window.
		<-sendEndOfStream
		if err := stream.Send(requestBodyResponseWithEOS(req.GetRequestBody().GetBody(), true)); err != nil {
			return err
		}
		for {
			if _, err := stream.Recv(); err != nil {
				return nil
			}
		}
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			for {
				in, err := stream.Recv()
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
				if err := stream.Send(&testpb.StreamingOutputCallResponse{
					Payload: &testpb.Payload{Body: in.GetPayload().GetBody()},
				}); err != nil {
					return err
				}
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_NONE,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SKIP,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send first message of size 120 bytes (overdrafts 100 window).
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: make([]byte, 120)}}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}

	// Send second message in background goroutine (must block).
	sendDone := make(chan error, 1)
	go func() {
		sendDone <- stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte("second-message")}})
	}()

	// Send should be blocked since the flow control window is negative.
	select {
	case <-sendDone:
		t.Fatalf("Message sent unexpectedly when flow control window is negative")
	case <-time.After(defaultTestShortTimeout):
	}

	// End the request direction.
	close(sendEndOfStream)

	// Verify second message unblocks and is discarded.
	select {
	case err := <-sendDone:
		if err != nil {
			t.Fatalf("stream.Send() failed after end_of_stream: %v", err)
		}
	case <-time.After(defaultTestTimeout):
		t.Fatalf("Timed out waiting for second message after end_of_stream")
	}

	// CloseSend and verify that only the first message reached the backend.
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}
	resp, err := stream.Recv()
	if err != nil {
		t.Fatalf("stream.Recv() failed: %v", err)
	}
	if got, want := len(resp.GetPayload().GetBody()), 120; got != want {
		t.Fatalf("Got response body of %d bytes, want %d", got, want)
	}
	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() returned error: %v, want io.EOF", err)
	}
}

// TestFlowControl_DownstreamToSidestream_StreamFailure tests the scenario where
// the external processor stream encounters a failure while a downstream send is
// blocked on flow control window depletion. Verifies that the blocked send
// unblocks and fails with the appropriate status error code.
func (s) TestFlowControl_DownstreamToSidestream_StreamFailure(t *testing.T) {
	const defaultWindowSize = 100
	overrideDefaultFlowControlWindow(t, defaultWindowSize)

	failStream := make(chan struct{})

	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive request header and respond with no mutations.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("expected request headers, got %v", req)
		}
		if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
			return err
		}

		// Receive first large message.
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestBody() == nil {
			return fmt.Errorf("expected request body, got %v", req)
		}
		if err := stream.Send(requestBodyResponse(req.GetRequestBody().GetBody())); err != nil {
			return err
		}

		// Wait for signal to fail the stream.
		<-failStream
		return status.Error(codes.Unavailable, "simulated processor stream failure")
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			for {
				in, err := stream.Recv()
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
				if err := stream.Send(&testpb.StreamingOutputCallResponse{
					Payload: &testpb.Payload{Body: in.GetPayload().GetBody()},
				}); err != nil {
					return err
				}
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_NONE,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SKIP,
		},
		FailureModeAllow: false,
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send first message of size 120 bytes (overdrafts 100 window).
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: make([]byte, 120)}}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}

	// Send second message in background goroutine (must block).
	sendDone := make(chan error, 1)
	go func() {
		sendDone <- stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte("second-message")}})
	}()

	// Send should be blocked since the flow control window is negative.
	select {
	case <-sendDone:
		t.Fatalf("Second message sent unexpectedly when flow control window is negative")
	case <-time.After(defaultTestShortTimeout):
	}

	// Trigger processor failure.
	close(failStream)

	// Verify second message unblocks with Internal error.
	select {
	case err := <-sendDone:
		if status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "simulated processor stream failure") {
			t.Fatalf("stream.Send() got error %v, want code %v containing 'simulated processor stream failure'", err, codes.Internal)
		}
	case <-time.After(defaultTestTimeout):
		t.Fatalf("Timed out waiting for second message to return error after stream failure")
	}
}

// TestFlowControl_UpstreamToSidestream_OverdraftAndUnblock tests the scenario
// where data plane server response messages overdraft the upstream to
// sidestream flow control window. Verifies that subsequent server response
// forwarding blocks while the window is depleted, and unblocks once a
// ServerWindowUpdate for upstream to sidestream is delivered.
func (s) TestFlowControl_UpstreamToSidestream_OverdraftAndUnblock(t *testing.T) {
	const defaultWindowSize = 100
	overrideDefaultFlowControlWindow(t, defaultWindowSize)

	sendWindowUpdate := make(chan struct{})

	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive request header and respond with no mutations.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("expected request headers, got %v", req)
		}
		if req.GetFlowControlInit() == nil || req.GetFlowControlInit().GetInitialWindowUpstreamToSidestream() != defaultWindowSize {
			return fmt.Errorf("expected initial flow control window %v, got %v", defaultWindowSize, req.GetFlowControlInit())
		}
		if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
			return err
		}

		// Receive response header and respond with no mutations.
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseHeaders() == nil {
			return fmt.Errorf("expected response headers, got %v", req)
		}
		if err := stream.Send(responseHeadersResponse(nil, nil)); err != nil {
			return err
		}

		// First large response body (120 bytes, overdrafts 100
		// upstream-to-sidestream window).
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseBody() == nil {
			return fmt.Errorf("expected response body, got %v", req)
		}
		if err := stream.Send(responseBodyResponse(nil)); err != nil {
			return err
		}

		// Wait for signal from test to send window update.
		<-sendWindowUpdate
		if err := stream.Send(serverWindowUpdateResponse(0, 150)); err != nil {
			return err
		}

		// Receive second response body (unblocked after window update).
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseBody() == nil {
			return fmt.Errorf("expected response body, got %v", req)
		}
		if err := stream.Send(responseBodyResponse(nil)); err != nil {
			return err
		}

		// Receive trailers and respond with no mutations.
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseTrailers() == nil {
			return fmt.Errorf("expected response trailers, got %v", req)
		}
		if err := stream.Send(responseTrailersResponse(nil, nil)); err != nil {
			return err
		}
		return nil
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			if _, err := stream.Recv(); err != nil {
				return err
			}
			// Send first large response (120 bytes).
			if err := stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: make([]byte, 120)},
			}); err != nil {
				return err
			}
			// Send second response (will block in filter until window is replenished).
			if err := stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: []byte("second-resp")},
			}); err != nil {
				return err
			}
			return nil
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_NONE,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	if err := stream.Send(&testpb.StreamingOutputCallRequest{
		Payload: &testpb.Payload{Body: []byte("c1")},
	}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}

	// Receive first response of 120 bytes.
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("stream.Recv() 1 failed: %v", err)
	}

	recvDone := make(chan error, 1)
	go func() {
		_, err := stream.Recv()
		recvDone <- err
	}()

	// Expect recv to be blocked.
	select {
	case <-recvDone:
		t.Fatalf("Second response was received before window update was delivered")
	case <-time.After(defaultTestShortTimeout):
	}

	// Trigger window update for upstream to sidestream
	close(sendWindowUpdate)

	// Verify second response now unblocks.
	select {
	case err := <-recvDone:
		if err != nil {
			t.Fatalf("stream.Recv() failed after window update: %v", err)
		}
	case <-time.After(defaultTestTimeout):
		t.Fatalf("Timed out waiting for response after window update")
	}

	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() expected EOF, got %v", err)
	}
}

// TestFlowControl_UpstreamToSidestream_PartialWindowUpdate tests the scenario
// where a partial window increment is received while the upstream to sidestream
// window is overdrafted. Verifies that server response forwarding remains
// blocked while the cumulative window quota remains <= 0, and unblocks only
// after a subsequent window update restores a positive window size.
func (s) TestFlowControl_UpstreamToSidestream_PartialWindowUpdate(t *testing.T) {
	const defaultWindowSize = 100
	overrideDefaultFlowControlWindow(t, defaultWindowSize)

	sendPartialUpdate := make(chan struct{})
	sendFinalUpdate := make(chan struct{})

	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive response header and respond with no mutations.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseHeaders() == nil {
			return fmt.Errorf("expected response headers, got %v", req)
		}
		if err := stream.Send(responseHeadersResponse(nil, nil)); err != nil {
			return err
		}

		// First large response body (120 bytes, overdrafts 100
		// upstream-to-sidestream window).
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseBody() == nil {
			return fmt.Errorf("expected response body, got %v", req)
		}
		if err := stream.Send(responseBodyResponse(nil)); err != nil {
			return err
		}

		// Partial window update (+10 bytes, window remains negative).
		<-sendPartialUpdate
		if err := stream.Send(serverWindowUpdateResponse(0, 10)); err != nil {
			return err
		}

		// Final window update (+50 bytes, window becomes positive).
		<-sendFinalUpdate
		if err := stream.Send(serverWindowUpdateResponse(0, 50)); err != nil {
			return err
		}

		// Receive second response body (unblocked after final window update).
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseBody() == nil {
			return fmt.Errorf("expected response body, got %v", req)
		}
		if err := stream.Send(responseBodyResponse(nil)); err != nil {
			return err
		}

		// Receive trailers and respond with no mutations.
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseTrailers() == nil {
			return fmt.Errorf("expected response trailers, got %v", req)
		}
		if err := stream.Send(responseTrailersResponse(nil, nil)); err != nil {
			return err
		}
		return nil
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			if _, err := stream.Recv(); err != nil {
				return err
			}
			// Send first large response (120 bytes).
			if err := stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: make([]byte, 120)},
			}); err != nil {
				return err
			}
			// Send second response (will block in filter until window is replenished).
			if err := stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: []byte("second-resp")},
			}); err != nil {
				return err
			}
			return nil
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SKIP,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_NONE,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	if err := stream.Send(&testpb.StreamingOutputCallRequest{
		Payload: &testpb.Payload{Body: []byte("c1")},
	}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}

	// Receive first response of 120 bytes.
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("stream.Recv() 1 failed: %v", err)
	}

	recvDone := make(chan error, 1)
	go func() {
		_, err := stream.Recv()
		recvDone <- err
	}()

	// Expect recv to be blocked since window is negative.
	select {
	case <-recvDone:
		t.Fatalf("Second response was received unexpectedly when window was negative")
	case <-time.After(defaultTestShortTimeout):
	}

	// Deliver partial update (+10). Recv must remain blocked.
	close(sendPartialUpdate)
	select {
	case <-recvDone:
		t.Fatalf("Second response was received unexpectedly after partial window update")
	case <-time.After(defaultTestShortTimeout):
	}

	// Deliver final update (+50). Recv must unblock.
	close(sendFinalUpdate)
	select {
	case err := <-recvDone:
		if err != nil {
			t.Fatalf("stream.Recv() failed after final window update: %v", err)
		}
	case <-time.After(defaultTestTimeout):
		t.Fatalf("Timed out waiting for response after final window update")
	}

	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() expected EOF, got %v", err)
	}
}

// TestFlowControl_UpstreamToSidestream_BypassUnblocks tests the scenario
// where flow control bypass is triggered while server response
// forwarding is blocked on upstream to sidestream window depletion. Verifies
// that the blocked response immediately unblocks and bypasses the external
// processor to the downstream client.
func (s) TestFlowControl_UpstreamToSidestream_BypassUnblocks(t *testing.T) {
	const defaultWindowSize = 100
	overrideDefaultFlowControlWindow(t, defaultWindowSize)

	sendDrain := make(chan struct{})

	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive response header and respond with no mutations.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseHeaders() == nil {
			return fmt.Errorf("expected response headers, got %v", req)
		}
		if err := stream.Send(responseHeadersResponse(nil, nil)); err != nil {
			return err
		}

		// Receive first large response body (120 bytes, overdrafts 100 window).
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseBody() == nil {
			return fmt.Errorf("expected response body, got %v", req)
		}
		if err := stream.Send(responseBodyResponse(req.GetResponseBody().GetBody())); err != nil {
			return err
		}

		// Wait for signal to trigger bypass via RequestDrainResponses: true.
		<-sendDrain
		if err := stream.Send(&v3procservicepb.ProcessingResponse{RequestDrainResponses: true}); err != nil {
			return err
		}
		for {
			resp, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if !resp.GetResponseBody().GetDrainComplete() {
				continue
			}
			if err := stream.Send(responseBodyDrainCompleteResponse()); err != nil {
				return err
			}
		}
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			if _, err := stream.Recv(); err != nil {
				return err
			}
			// Send first large response (120 bytes).
			if err := stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: make([]byte, 120)},
			}); err != nil {
				return err
			}
			// Send second response (will block in filter until bypass is triggered).
			if err := stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: []byte("second-resp")},
			}); err != nil {
				return err
			}
			return nil
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SKIP,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_NONE,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	if err := stream.Send(&testpb.StreamingOutputCallRequest{
		Payload: &testpb.Payload{Body: []byte("c1")},
	}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}

	// Receive first response of 120 bytes.
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("stream.Recv() 1 failed: %v", err)
	}

	recvDone := make(chan error, 1)
	go func() {
		_, err := stream.Recv()
		recvDone <- err
	}()

	// Expect recv to be blocked since window is negative.
	select {
	case <-recvDone:
		t.Fatalf("Second response was received unexpectedly when window was negative")
	case <-time.After(defaultTestShortTimeout):
	}

	// Trigger bypass.
	close(sendDrain)

	// Verify second response now unblocks.
	select {
	case err := <-recvDone:
		if err != nil {
			t.Fatalf("stream.Recv() failed after bypass: %v", err)
		}
	case <-time.After(defaultTestTimeout):
		t.Fatalf("Timed out waiting for second response after bypass")
	}

	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() expected EOF, got %v", err)
	}
}

// TestFlowControl_UpstreamToSidestream_StreamFailure tests the scenario where
// the external processor stream encounters a failure while server response
// forwarding is blocked on upstream to sidestream window depletion. Verifies
// that the blocked response unblocks and fails with the appropriate status
// error code.
func (s) TestFlowControl_UpstreamToSidestream_StreamFailure(t *testing.T) {
	const defaultWindowSize = 100
	overrideDefaultFlowControlWindow(t, defaultWindowSize)

	failStream := make(chan struct{})

	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive response header and respond with no mutations.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseHeaders() == nil {
			return fmt.Errorf("expected response headers, got %v", req)
		}
		if err := stream.Send(responseHeadersResponse(nil, nil)); err != nil {
			return err
		}

		// Receive first large response body (120 bytes, overdrafts 100 window).
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseBody() == nil {
			return fmt.Errorf("expected response body, got %v", req)
		}
		if err := stream.Send(responseBodyResponse(req.GetResponseBody().GetBody())); err != nil {
			return err
		}

		// Wait for signal to fail the stream.
		<-failStream
		return status.Error(codes.Unavailable, "simulated processor stream failure")
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			if _, err := stream.Recv(); err != nil {
				return err
			}
			// Send first large response (120 bytes).
			if err := stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: make([]byte, 120)},
			}); err != nil {
				return err
			}
			// Send second response (will block in filter until stream fails).
			if err := stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: []byte("second-resp")},
			}); err != nil {
				return err
			}
			return nil
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SKIP,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_NONE,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
		FailureModeAllow: false,
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	if err := stream.Send(&testpb.StreamingOutputCallRequest{
		Payload: &testpb.Payload{Body: []byte("c1")},
	}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}

	// Receive first response of 120 bytes.
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("stream.Recv() 1 failed: %v", err)
	}

	recvDone := make(chan error, 1)
	go func() {
		_, err := stream.Recv()
		recvDone <- err
	}()

	// Expect recv to be blocked since window is negative.
	select {
	case <-recvDone:
		t.Fatalf("Second response was received unexpectedly when window was negative")
	case <-time.After(defaultTestShortTimeout):
	}

	// Trigger processor failure.
	close(failStream)

	// Verify second response unblocks with Internal error.
	select {
	case err := <-recvDone:
		if status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "simulated processor stream failure") {
			t.Fatalf("stream.Recv() got error %v, want code %v containing 'simulated processor stream failure'", err, codes.Internal)
		}
	case <-time.After(defaultTestTimeout):
		t.Fatalf("Timed out waiting for response to return error after stream failure")
	}
}

// TestFlowControl_SidestreamToDownstream_WindowUpdate tests the scenario where
// mutated response bodies received from the external processor are read by the
// downstream client application. Verifies that reading a response body of size
// greater than or equal to defaultWindowSize/2 triggers a standalone
// ClientWindowUpdate for sidestream to downstream.
func (s) TestFlowControl_SidestreamToDownstream_WindowUpdate(t *testing.T) {
	const defaultWindowSize = 100
	overrideDefaultFlowControlWindow(t, defaultWindowSize)

	windowUpdateReceived := make(chan struct{})

	// Response body: send a body >= defaultWindowSize/2 (60 bytes >= 50).
	resp60 := &testpb.StreamingOutputCallResponse{Payload: &testpb.Payload{Body: make([]byte, 60)}}
	respBytes, err := proto.Marshal(resp60)
	if err != nil {
		t.Fatalf("proto.Marshal failed: %v", err)
	}
	wantInc := int64(len(respBytes))

	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		for {
			req, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			switch {
			case req.GetRequestHeaders() != nil:
				if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
					return err
				}
			case req.GetResponseHeaders() != nil:
				if err := stream.Send(responseHeadersResponse(nil, nil)); err != nil {
					return err
				}
			case req.GetResponseBody() != nil:
				if err := stream.Send(responseBodyResponse(respBytes)); err != nil {
					return err
				}
			case req.GetClientWindowUpdate() != nil:
				// Expect standalone ClientWindowUpdate from client when application
				// reads the 60-byte body.
				inc := req.GetClientWindowUpdate().GetWindowIncrementSidestreamToDownstream()
				if inc >= wantInc {
					close(windowUpdateReceived)
				}
			case req.GetResponseTrailers() != nil:
				if err := stream.Send(responseTrailersResponse(nil, nil)); err != nil {
					return err
				}
			}
		}
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			if _, err := stream.Recv(); err != nil {
				return err
			}
			if err := stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: []byte("resp")},
			}); err != nil {
				return err
			}
			for {
				if _, err := stream.Recv(); err != nil {
					if err == io.EOF {
						return nil
					}
					return err
				}
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_NONE,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	if err := stream.Send(&testpb.StreamingOutputCallRequest{
		Payload: &testpb.Payload{Body: []byte("c1")},
	}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}

	// Read the 40k response. This triggers the window update
	// (>defaultWindowSize/2).
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("stream.Recv() failed: %v", err)
	}

	select {
	case <-windowUpdateReceived:
	case <-time.After(defaultTestTimeout):
		t.Fatalf("Timed out waiting for ClientWindowUpdate on sidestream to downstream")
	}

	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}
	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() expected EOF, got %v", err)
	}
}

// TestFlowControl_SidestreamToUpstream_WindowUpdate tests the scenario where
// mutated request bodies received from the external processor are forwarded to
// the data plane server. Verifies that forwarding a request body of size
// greater than or equal to defaultWindowSize/2 triggers a standalone
// ClientWindowUpdate for sidestream to upstream.
func (s) TestFlowControl_SidestreamToUpstream_WindowUpdate(t *testing.T) {
	const defaultWindowSize = 100
	overrideDefaultFlowControlWindow(t, defaultWindowSize)

	windowUpdateReceived := make(chan struct{})

	// Request body: client sends small body, extproc returns mutated body >= 50
	// bytes (60 bytes).
	req60 := &testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: make([]byte, 60)}}
	reqBytes, err := proto.Marshal(req60)
	if err != nil {
		t.Fatalf("proto.Marshal failed: %v", err)
	}
	wantInc := int64(len(reqBytes))

	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		for {
			req, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			switch {
			case req.GetRequestHeaders() != nil:
				if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
					return err
				}
			case req.GetRequestBody() != nil:
				if req.GetRequestBody().GetEndOfStreamWithoutMessage() {
					if err := stream.Send(requestBodyResponseWithEOS(nil, true)); err != nil {
						return err
					}
				} else {
					if err := stream.Send(requestBodyResponse(reqBytes)); err != nil {
						return err
					}
				}
			case req.GetClientWindowUpdate() != nil:
				// Expect standalone ClientWindowUpdate when filter pulls 60-byte body
				// from buffer and forwards to dataplane.
				inc := req.GetClientWindowUpdate().GetWindowIncrementSidestreamToUpstream()
				if inc >= wantInc {
					close(windowUpdateReceived)
				}
			}
		}
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			for {
				_, err := stream.Recv()
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
				if err := stream.Send(&testpb.StreamingOutputCallResponse{
					Payload: &testpb.Payload{Body: []byte("ack")},
				}); err != nil {
					return err
				}
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_NONE,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SKIP,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send message 1.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{
		Payload: &testpb.Payload{Body: []byte("c1")},
	}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}

	// Wait for filter to pull mutated 40k body from buffer and deliver window
	// update.
	select {
	case <-windowUpdateReceived:
	case <-time.After(defaultTestTimeout):
		t.Fatalf("Timed out waiting for ClientWindowUpdate on sidestream to upstream")
	}

	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("stream.Recv() failed: %v", err)
	}
	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() expected EOF, got %v", err)
	}
}

// TestFlowControl_PiggybackedWindowUpdates tests the scenario where mutated
// request and response bodies smaller than defaultWindowSize/2 accumulate
// pending flow control increments. Verifies that both sidestream to upstream
// and sidestream to downstream window increments are piggybacked onto
// subsequent processing requests.
func (s) TestFlowControl_PiggybackedWindowUpdates(t *testing.T) {
	const defaultWindowSize = 100
	overrideDefaultFlowControlWindow(t, defaultWindowSize)

	downstreamPiggybackedReceived := grpcsync.NewEvent()
	upstreamPiggybackedReceived := grpcsync.NewEvent()

	mutatedResp := &testpb.StreamingOutputCallResponse{Payload: &testpb.Payload{Body: make([]byte, 15)}}
	mutatedRespBytes, err := proto.Marshal(mutatedResp)
	if err != nil {
		t.Fatalf("proto.Marshal failed: %v", err)
	}
	wantRespInc := int64(len(mutatedRespBytes))

	mutatedReq := &testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: make([]byte, 20)}}
	mutatedReqBytes, err := proto.Marshal(mutatedReq)
	if err != nil {
		t.Fatalf("proto.Marshal failed: %v", err)
	}
	wantReqInc := int64(len(mutatedReqBytes))

	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		for {
			req, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}

			// Check for piggybacked window updates on ProcessingRequests.
			if update := req.GetClientWindowUpdate(); update != nil {
				if update.GetWindowIncrementSidestreamToDownstream() >= wantRespInc {
					downstreamPiggybackedReceived.Fire()
				}
				if update.GetWindowIncrementSidestreamToUpstream() >= wantReqInc {
					upstreamPiggybackedReceived.Fire()
				}
			}

			switch {
			case req.GetRequestHeaders() != nil:
				if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
					return err
				}
			case req.GetRequestBody() != nil:
				if req.GetRequestBody().GetEndOfStreamWithoutMessage() {
					if err := stream.Send(requestBodyResponseWithEOS(nil, true)); err != nil {
						return err
					}
				} else {
					if err := stream.Send(requestBodyResponse(mutatedReqBytes)); err != nil {
						return err
					}
				}
			case req.GetResponseBody() != nil:
				if err := stream.Send(responseBodyResponse(mutatedRespBytes)); err != nil {
					return err
				}
			case req.GetResponseTrailers() != nil:
				if err := stream.Send(responseTrailersResponse(nil, nil)); err != nil {
					return err
				}
			}
		}
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			in, err := stream.Recv()
			if err != nil {
				return err
			}
			if err := stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: in.GetPayload().GetBody()},
			}); err != nil {
				return err
			}
			for {
				if _, err := stream.Recv(); err != nil {
					if err == io.EOF {
						return nil
					}
					return err
				}
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	client := testgrpc.NewTestServiceClient(cc)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send request 1 (mutated by extproc to < defaultWindowSize/2, so its
	// sidestream-to-upstream window increment stays pending for piggybacking).
	if err := stream.Send(&testpb.StreamingOutputCallRequest{
		Payload: &testpb.Payload{Body: []byte("c1")},
	}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}

	// Read response 1 (mutated by extproc to < defaultWindowSize/2, so its
	// sidestream-to-downstream window increment stays pending for piggybacking).
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("stream.Recv() failed: %v", err)
	}

	// CloseSend sends EndOfStreamWithoutMessage to proc server, piggybacking
	// pending window updates (including upstream if ResponseBody was dispatched
	// before requestForwardingToDataplaneLoop updated pendingReqWindowUpdate).
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}

	// Verify that both upstream and downstream piggybacked window updates are
	// received.
	select {
	case <-upstreamPiggybackedReceived.Done():
	case <-time.After(defaultTestTimeout):
		t.Fatalf("Timed out waiting for upstream piggybacked window update on processor stream")
	}
	select {
	case <-downstreamPiggybackedReceived.Done():
	case <-time.After(defaultTestTimeout):
		t.Fatalf("Timed out waiting for downstream piggybacked window update on processor stream")
	}

	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() expected EOF, got %v", err)
	}
}

// TestUntrustedServerAllowedGRPCServices tests the ext_proc filter when the
// xDS server is not configured with the trusted_xds_server feature. On this
// path the credentials in the GrpcService proto are ignored, and the filter
// config is accepted only because the external processor's target is present
// in the bootstrap allowed_grpc_services map, whose credentials are used for
// the side channel (gRFC A102). Verifies that a data-plane RPC flows through
// the external processor end-to-end.
func (s) TestUntrustedServerAllowedGRPCServices(t *testing.T) {
	const mutatedHeader = "request-mutated"
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		for {
			req, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if req.GetRequestHeaders() == nil {
				return fmt.Errorf("unexpected message from client: %v", req)
			}
			if err := stream.Send(requestHeadersResponse(map[string]string{mutatedHeader: "true"}, nil)); err != nil {
				return err
			}
		}
	})

	// Start a test backend that verifies the header mutation performed by the
	// external processor.
	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		UnaryCallF: func(ctx context.Context, _ *testpb.SimpleRequest) (*testpb.SimpleResponse, error) {
			md, ok := metadata.FromIncomingContext(ctx)
			if !ok {
				return nil, fmt.Errorf("server did not receive incoming metadata")
			}
			if vals := md.Get(mutatedHeader); len(vals) == 0 || vals[0] != "true" {
				return nil, fmt.Errorf("missing or invalid %q header: %v", mutatedHeader, vals)
			}
			return &testpb.SimpleResponse{}, nil
		},
	})
	defer stub.Stop()

	// Create bootstrap configuration without the trusted_xds_server server
	// feature, and with the external processor's target present in the
	// allowed_grpc_services map.
	managementServer := e2e.StartManagementServer(t, e2e.ManagementServerOptions{AllowResourceSubset: true})
	nodeID := uuid.New().String()
	bc, err := bootstrap.NewContentsForTesting(bootstrap.ConfigOptionsForTesting{
		Servers:             fmt.Appendf(nil, `[{"server_uri": "passthrough:///%s", "channel_creds": [{"type": "insecure"}]}]`, managementServer.Address),
		Node:                fmt.Appendf(nil, `{"id": %q}`, nodeID),
		AllowedGRPCServices: fmt.Appendf(nil, `{%q: {"channel_creds": [{"type": "insecure"}]}}`, lisAddr),
	})
	if err != nil {
		t.Fatalf("Failed to create bootstrap contents: %v", err)
	}
	xdsResolver, err := grpcinternal.NewXDSResolverWithConfigForTesting.(func([]byte) (resolver.Builder, error))(bc)
	if err != nil {
		t.Fatalf("Failed to create xDS resolver: %v", err)
	}

	cc, err := setupTestClientWithResolver(t, managementServer, nodeID, xdsResolver, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseHeaderMode: v3procfilterpb.ProcessingMode_SKIP,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	client := testgrpc.NewTestServiceClient(cc)
	if _, err := client.UnaryCall(ctx, &testpb.SimpleRequest{}); err != nil {
		t.Fatalf("UnaryCall() failed: %v", err)
	}
}

// TestBidiStreamingProcStreamFailureBeforeHalfClose tests the scenario where
// the external processor stream fails after one message is sent and one
// message is received on a bidi streaming RPC, but before the half-close, with
// failure_mode_allow set to false, in both normal and observability mode.
// Verifies that CloseSend returns nil and Recv returns the processor failure
// status.
func (s) TestBidiStreamingProcStreamFailureBeforeHalfClose(t *testing.T) {
	tests := []struct {
		name              string
		observabilityMode bool
	}{
		{
			name:              "NormalMode",
			observabilityMode: false,
		},
		{
			name:              "ObservabilityMode",
			observabilityMode: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			failProc := make(chan struct{})
			lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				// Receive request headers and respond with no mutations.
				if _, err := stream.Recv(); err != nil {
					return err
				}
				if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
					return err
				}
				// Receive the request body and send it back unmodified.
				req, err := stream.Recv()
				if err != nil {
					return err
				}
				if err := stream.Send(requestBodyResponse(req.GetRequestBody().GetBody())); err != nil {
					return err
				}
				// Fail once the client has received the response.
				select {
				case <-failProc:
				case <-stream.Context().Done():
				}
				return status.Error(codes.Unavailable, "abrupt stream failure")
			})

			stub := stubserver.StartTestService(t, &stubserver.StubServer{
				FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
					for {
						in, err := stream.Recv()
						if err != nil {
							return err
						}
						if err := stream.Send(&testpb.StreamingOutputCallResponse{Payload: in.GetPayload()}); err != nil {
							return err
						}
					}
				},
			})
			defer stub.Stop()

			cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
				ProcessingMode: &v3procfilterpb.ProcessingMode{
					RequestHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
					RequestBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
					ResponseHeaderMode: v3procfilterpb.ProcessingMode_SKIP,
				},
				FailureModeAllow:     false,
				ObservabilityMode:    tc.observabilityMode,
				DeferredCloseTimeout: durationpb.New(defaultTestShortTimeout),
			}, stub.Address)
			if err != nil {
				t.Fatalf("Failed to dial: %v", err)
			}
			defer cc.Close()
			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			onFinishCalled := make(chan struct{})
			onFinish := grpc.OnFinish(func(error) { close(onFinishCalled) })

			client := testgrpc.NewTestServiceClient(cc)
			stream, err := client.FullDuplexCall(ctx, onFinish)
			if err != nil {
				t.Fatalf("FullDuplexCall() failed: %v", err)
			}
			if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
				t.Fatalf("stream.Send() failed: %v", err)
			}
			if _, err := stream.Recv(); err != nil {
				t.Fatalf("stream.Recv() failed: %v", err)
			}

			// Fail the processor stream. The ext_proc filter finishes the RPC
			// when the processor stream fails, which calls OnFinish. Wait for
			// it to ensure the failure happens before the half-close.
			close(failProc)
			select {
			case <-onFinishCalled:
			case <-ctx.Done():
				t.Fatal("Timeout waiting for OnFinish to be called")
			}

			if err := stream.CloseSend(); err != nil {
				t.Fatalf("stream.CloseSend() = %v, want nil", err)
			}
			if _, err := stream.Recv(); status.Code(err) != codes.Internal {
				t.Fatalf("stream.Recv() returned error code %v, want %v (error: %v)", status.Code(err), codes.Internal, err)
			}
		})
	}
}

// TestStreamingContextCanceledBeforeHalfClose tests the scenario where the RPC
// context of a streaming RPC is canceled before CloseSend is called. Verifies
// that CloseSend returns nil.
func (s) TestStreamingContextCanceledBeforeHalfClose(t *testing.T) {
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive request headers and respond with no mutations.
		if _, err := stream.Recv(); err != nil {
			return err
		}
		if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
			return err
		}
		// Receive request body messages without responding.
		for {
			if _, err := stream.Recv(); err != nil {
				return err
			}
		}
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			_, err := stream.Recv()
			return err
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode: v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:   v3procfilterpb.ProcessingMode_GRPC,
		},
		FailureModeAllow: false,
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}
	// Context() blocks until the dataplane stream is created.
	stream.Context()
	cancel()

	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() = %v, want nil", err)
	}
}

func marshalStreamingRequest(t *testing.T, body string) []byte {
	t.Helper()
	b, err := proto.Marshal(&testpb.StreamingOutputCallRequest{
		Payload: &testpb.Payload{Body: []byte(body)},
	})
	if err != nil {
		t.Fatalf("proto.Marshal() failed: %v", err)
	}
	return b
}

func marshalStreamingResponse(t *testing.T, body string) []byte {
	t.Helper()
	b, err := proto.Marshal(&testpb.StreamingOutputCallResponse{
		Payload: &testpb.Payload{Body: []byte(body)},
	})
	if err != nil {
		t.Fatalf("proto.Marshal() failed: %v", err)
	}
	return b
}

// TestBidirectionalDraining_RequestDrain tests the scenario where the external
// processor initiates draining for the request path by sending
// request_drain_requests. It verifies that the filter executes the drain
// handshake (sending and expecting drain_complete), subsequent client request
// messages bypass the external processor directly to the dataplane backend, and
// response messages continue to be processed by the external processor.
func (s) TestBidirectionalDraining_RequestDrain(t *testing.T) {
	const (
		reqBodyC1Mutated  = "c1_mutated"
		respBodyS1Mutated = "s1_mutated"
	)

	drainCompleteReceived := make(chan struct{})

	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive and allow request headers.
		reqHdr, err := stream.Recv()
		if err != nil {
			return err
		}
		if reqHdr.GetRequestHeaders() == nil {
			return fmt.Errorf("proc server got %v, want RequestHeaders", reqHdr)
		}
		if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
			return err
		}

		// Receive first client message c1 and initiate request drain.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestBody() == nil {
			return fmt.Errorf("proc server got %v, want RequestBody", req)
		}
		resp := requestBodyResponse(marshalStreamingRequest(t, reqBodyC1Mutated))
		resp.RequestDrainRequests = true
		if err := stream.Send(resp); err != nil {
			return err
		}

		// Complete drain handshake on RequestBody.
		drainReq, err := stream.Recv()
		if err != nil {
			return err
		}
		if !drainReq.GetRequestBody().GetDrainComplete() {
			return fmt.Errorf("proc server got %v, want RequestBody with DrainComplete=true", drainReq)
		}
		if err := stream.Send(requestBodyDrainCompleteResponse()); err != nil {
			return err
		}
		close(drainCompleteReceived)

		// Response path is not drained, so response headers, s1, and response
		// trailers are still processed by ExtProc.
		respHdr, err := stream.Recv()
		if err != nil {
			return err
		}
		if respHdr.GetResponseHeaders() == nil {
			return fmt.Errorf("proc server got %v, want ResponseHeaders", respHdr)
		}
		if err := stream.Send(responseHeadersResponse(nil, nil)); err != nil {
			return err
		}

		respReq, err := stream.Recv()
		if err != nil {
			return err
		}
		if respReq.GetResponseBody() == nil {
			return fmt.Errorf("proc server got %v, want ResponseBody", respReq)
		}
		if err := stream.Send(responseBodyResponse(marshalStreamingResponse(t, respBodyS1Mutated))); err != nil {
			return err
		}

		// Receive response trailers and respond.
		trailerReq, err := stream.Recv()
		if err != nil {
			return err
		}
		if trailerReq.GetResponseTrailers() == nil {
			return fmt.Errorf("proc server got %v, want ResponseTrailers", trailerReq)
		}
		return stream.Send(responseTrailersResponse(nil, nil))
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			// Receive c1 (mutated by ExtProc).
			in1, err := stream.Recv()
			if err != nil {
				return err
			}
			if got, want := string(in1.GetPayload().GetBody()), reqBodyC1Mutated; got != want {
				return fmt.Errorf("backend server received unexpected request body %q, want %q", got, want)
			}

			// Receive c2 (bypassed ExtProc, unmutated).
			in2, err := stream.Recv()
			if err != nil {
				return err
			}
			if got, want := string(in2.GetPayload().GetBody()), reqBodyC2; got != want {
				return fmt.Errorf("backend server received unexpected request body %q, want %q", got, want)
			}

			// Send s1 (to be mutated by ExtProc).
			return stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: []byte(respBodyS1)},
			})
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send c1, which triggers the request drain handshake.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
		t.Fatalf("stream.Send(c1) failed: %v", err)
	}

	// Wait for the request drain handshake to complete before sending c2.
	select {
	case <-drainCompleteReceived:
	case <-ctx.Done():
		t.Fatalf("Timed out waiting for drain_complete on processor stream")
	}

	// Send c2 and half-close; both bypass ExtProc directly to the backend.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC2)}}); err != nil {
		t.Fatalf("stream.Send(c2) failed: %v", err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}

	// Receive s1 (mutated by ExtProc, confirming response path is still active).
	resp1, err := stream.Recv()
	if err != nil {
		t.Fatalf("stream.Recv(s1) failed: %v", err)
	}
	if got, want := string(resp1.GetPayload().GetBody()), respBodyS1Mutated; got != want {
		t.Fatalf("Got response %q, want %q", got, want)
	}

	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() returned error: %v, want io.EOF", err)
	}
}

// TestBidirectionalDraining_RequestDrain_ContinuousStreaming tests the scenario
// where the external processor requests both a request-direction drain (at
// client message 5) and a response-direction drain (at server message 5) in the
// middle of a full-duplex streaming RPC while messages are continuously being
// sent and received. It verifies that the filter completes both drain
// handshakes without dropping messages and delivers all messages in order with
// no data loss.
func (s) TestBidirectionalDraining_ContinuousStreaming(t *testing.T) {
	const (
		totalMessages       = 100
		drainAfterReqCount  = 5
		drainAfterRespCount = 5
	)

	reqCount := 0
	respCount := 0
	reqDrainCompleteCh := make(chan struct{})
	respDrainCompleteCh := make(chan struct{})

	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		reqDrainCompleteSeen := false
		respDrainCompleteSeen := false
		for {
			req, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}

			switch {
			case req.GetRequestBody() != nil:
				// Once request drain_complete has been seen, no further RequestBody messages should arrive.
				if reqDrainCompleteSeen {
					return fmt.Errorf("proc server got unexpected RequestBody after drain complete: %v", req)
				}
				if req.GetRequestBody().GetDrainComplete() {
					// Echo drain_complete to finish the request drain handshake.
					reqDrainCompleteSeen = true
					if err := stream.Send(requestBodyDrainCompleteResponse()); err != nil {
						return err
					}
					close(reqDrainCompleteCh)
				} else if req.GetRequestBody().GetEndOfStream() {
					if err := stream.Send(requestBodyResponseWithEOS(req.GetRequestBody().GetBody(), true)); err != nil {
						return err
					}
				} else {
					// Initiate request drain after drainAfterReqCount messages.
					reqCount++
					resp := requestBodyResponse(req.GetRequestBody().GetBody())
					if reqCount == drainAfterReqCount {
						resp.RequestDrainRequests = true
					}
					if err := stream.Send(resp); err != nil {
						return err
					}
				}
			case req.GetResponseBody() != nil:
				// Once response drain_complete has been seen, no further ResponseBody messages should arrive.
				if respDrainCompleteSeen {
					return fmt.Errorf("proc server got unexpected ResponseBody after drain complete: %v", req)
				}
				if req.GetResponseBody().GetDrainComplete() {
					// Echo drain_complete to finish the response drain handshake.
					respDrainCompleteSeen = true
					if err := stream.Send(responseBodyDrainCompleteResponse()); err != nil {
						return err
					}
					close(respDrainCompleteCh)
				} else {
					// Initiate response drain after drainAfterRespCount messages.
					respCount++
					resp := responseBodyResponse(req.GetResponseBody().GetBody())
					if respCount == drainAfterRespCount {
						resp.RequestDrainResponses = true
					}
					if err := stream.Send(resp); err != nil {
						return err
					}
				}
			case req.GetResponseTrailers() != nil:
				if respDrainCompleteSeen {
					return fmt.Errorf("proc server got unexpected ResponseTrailers after drain complete: %v", req)
				}
				if err := stream.Send(responseTrailersResponse(nil, nil)); err != nil {
					return err
				}
			default:
				return fmt.Errorf("proc server got unexpected message: %v", req)
			}
		}
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			// Verify each client request arrives in order without any dropped
			// messages, and echo its payload back as a response.
			receivedCount := 0
			for {
				in, err := stream.Recv()
				if err == io.EOF {
					if receivedCount != totalMessages {
						return fmt.Errorf("backend received %d client messages, want %d", receivedCount, totalMessages)
					}
					return nil
				}
				if err != nil {
					return err
				}
				if got, want := string(in.GetPayload().GetBody()), fmt.Sprintf("msg-%03d", receivedCount); got != want {
					return fmt.Errorf("backend message %d: got body %q, want %q", receivedCount, got, want)
				}
				receivedCount++
				if err := stream.Send(&testpb.StreamingOutputCallResponse{
					Payload: in.GetPayload(),
				}); err != nil {
					return err
				}
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SKIP,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Start a receiver goroutine to read all echoed responses in order.
	recvErrCh := make(chan error, 1)
	go func() {
		receivedCount := 0
		for {
			resp, err := stream.Recv()
			if err == io.EOF {
				if receivedCount != totalMessages {
					recvErrCh <- fmt.Errorf("received %d messages, want %d", receivedCount, totalMessages)
					return
				}
				recvErrCh <- nil
				return
			}
			if err != nil {
				recvErrCh <- fmt.Errorf("stream.Recv() failed: %v", err)
				return
			}
			want := fmt.Sprintf("msg-%03d", receivedCount)
			if got := string(resp.GetPayload().GetBody()); got != want {
				recvErrCh <- fmt.Errorf("message %d: got body %q, want %q", receivedCount, got, want)
				return
			}
			receivedCount++
		}
	}()

	// Send all request messages while responses are echoed concurrently.
	for i := 0; i < totalMessages; i++ {
		msg := fmt.Sprintf("msg-%03d", i)
		if err := stream.Send(&testpb.StreamingOutputCallRequest{
			Payload: &testpb.Payload{Body: []byte(msg)},
		}); err != nil {
			t.Fatalf("stream.Send(%s) failed: %v", msg, err)
		}
	}

	// Verify that both mid-stream drain handshakes complete before closing the
	// stream.
	select {
	case <-reqDrainCompleteCh:
	case <-ctx.Done():
		t.Fatalf("Timed out waiting for mid-stream request drain handshake to complete")
	}

	select {
	case <-respDrainCompleteCh:
	case <-ctx.Done():
		t.Fatalf("Timed out waiting for mid-stream response drain handshake to complete")
	}

	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}

	select {
	case err := <-recvErrCh:
		if err != nil {
			t.Fatalf("Receiver goroutine failed: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("Timed out waiting for receiver goroutine to receive all %d messages", totalMessages)
	}
}

// TestBidirectionalDraining_ResponseDrain tests the scenario where the external
// processor initiates draining for the response path by sending
// request_drain_responses. It verifies that the filter executes the drain
// handshake (sending and expecting drain_complete), subsequent server response
// messages and trailers bypass the external processor directly to the client,
// and request messages continue to be processed by the external processor.
func (s) TestBidirectionalDraining_ResponseDrain(t *testing.T) {
	const (
		reqBodyC1Mutated  = "c1_mutated"
		reqBodyC2Mutated  = "c2_mutated"
		respBodyS1Mutated = "s1_mutated"
	)

	drainCompleteReceived := make(chan struct{})

	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive and allow request headers.
		reqHdr, err := stream.Recv()
		if err != nil {
			return err
		}
		if reqHdr.GetRequestHeaders() == nil {
			return fmt.Errorf("proc server got %v, want RequestHeaders", reqHdr)
		}
		if err := stream.Send(requestHeadersResponse(nil, nil)); err != nil {
			return err
		}

		// Receive client message c1 and mutate it.
		req1, err := stream.Recv()
		if err != nil {
			return err
		}
		if req1.GetRequestBody() == nil {
			return fmt.Errorf("proc server got %v, want RequestBody", req1)
		}
		if err := stream.Send(requestBodyResponse(marshalStreamingRequest(t, reqBodyC1Mutated))); err != nil {
			return err
		}

		// Receive server response s1 and initiate response drain.
		respReq1, err := stream.Recv()
		if err != nil {
			return err
		}
		if respReq1.GetResponseBody() == nil {
			return fmt.Errorf("proc server got %v, want ResponseBody", respReq1)
		}
		drainResp := responseBodyResponse(marshalStreamingResponse(t, respBodyS1Mutated))
		drainResp.RequestDrainResponses = true
		if err := stream.Send(drainResp); err != nil {
			return err
		}

		// Complete drain handshake on ResponseBody.
		drainReq, err := stream.Recv()
		if err != nil {
			return err
		}
		if !drainReq.GetResponseBody().GetDrainComplete() {
			return fmt.Errorf("proc server got %v, want ResponseBody with DrainComplete=true", drainReq)
		}
		if err := stream.Send(responseBodyDrainCompleteResponse()); err != nil {
			return err
		}
		close(drainCompleteReceived)

		// Request path is not drained, so c2 and half-close are still processed by ExtProc.
		req2, err := stream.Recv()
		if err != nil {
			return err
		}
		if req2.GetRequestBody() == nil {
			return fmt.Errorf("proc server got %v, want RequestBody for c2", req2)
		}
		if err := stream.Send(requestBodyResponse(marshalStreamingRequest(t, reqBodyC2Mutated))); err != nil {
			return err
		}

		halfCloseReq, err := stream.Recv()
		if err != nil {
			return err
		}
		if !halfCloseReq.GetRequestBody().GetEndOfStream() {
			return fmt.Errorf("proc server got %v, want RequestBody with EndOfStream=true", halfCloseReq)
		}
		return stream.Send(requestBodyResponseWithEOS(nil, true))
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			// Receive c1 (mutated by ExtProc).
			in1, err := stream.Recv()
			if err != nil {
				return err
			}
			if got, want := string(in1.GetPayload().GetBody()), reqBodyC1Mutated; got != want {
				return fmt.Errorf("backend server received unexpected request body %q, want %q", got, want)
			}

			// Send s1 (to be mutated by ExtProc, triggering response drain).
			if err := stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: []byte(respBodyS1)},
			}); err != nil {
				return err
			}

			// Receive c2 (mutated by ExtProc, confirming request path is still active).
			in2, err := stream.Recv()
			if err != nil {
				return err
			}
			if got, want := string(in2.GetPayload().GetBody()), reqBodyC2Mutated; got != want {
				return fmt.Errorf("backend server received unexpected request body %q, want %q", got, want)
			}

			// Send s2 and trailers (both bypass ExtProc and reach client directly).
			stream.SetTrailer(metadata.Pairs("x-resp-trailer", "trailer-val"))
			return stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: []byte(respBodyS2)},
			})
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send c1 (processed and mutated by ExtProc).
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
		t.Fatalf("stream.Send(c1) failed: %v", err)
	}

	// Receive s1 (mutated by ExtProc).
	resp1, err := stream.Recv()
	if err != nil {
		t.Fatalf("stream.Recv(s1) failed: %v", err)
	}
	if got, want := string(resp1.GetPayload().GetBody()), respBodyS1Mutated; got != want {
		t.Fatalf("Got response %q, want %q", got, want)
	}

	// Send c2 and half-close (still processed and mutated by ExtProc).
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC2)}}); err != nil {
		t.Fatalf("stream.Send(c2) failed: %v", err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}

	// Receive s2 and trailers (both bypassed ExtProc unmutated).
	resp2, err := stream.Recv()
	if err != nil {
		t.Fatalf("stream.Recv(s2) failed: %v", err)
	}
	if got, want := string(resp2.GetPayload().GetBody()), respBodyS2; got != want {
		t.Fatalf("Got response %q, want %q", got, want)
	}

	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() returned error: %v, want io.EOF", err)
	}

	got := stream.Trailer()
	if vals := got.Get("x-resp-trailer"); len(vals) != 1 || vals[0] != "trailer-val" {
		t.Fatalf("Trailer() returned %v, want x-resp-trailer containing 'trailer-val'", got)
	}

	// Verify response drain handshake completed.
	select {
	case <-drainCompleteReceived:
	case <-ctx.Done():
		t.Fatalf("Timed out waiting for drain_complete on processor stream")
	}

}

// TestBidirectionalDraining_RequestDrainIgnoredAfterEOS tests the scenario
// where the external processor sends request_drain_requests after the filter
// has already sent a request body message with end_of_stream: true. It verifies
// that the filter ignores the drain request and does not send a drain_complete
// message.
func (s) TestBidirectionalDraining_RequestDrainIgnoredAfterEOS(t *testing.T) {
	const reqBodyC1Mutated = "c1_mutated"

	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive client message c1.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestBody() == nil {
			return fmt.Errorf("proc server got %v, want RequestBody", req)
		}

		// Receive client half-close (EndOfStream=true) before responding to c1.
		halfCloseReq, err := stream.Recv()
		if err != nil {
			return err
		}
		if !halfCloseReq.GetRequestBody().GetEndOfStream() {
			return fmt.Errorf("proc server got %v, want RequestBody with EndOfStream=true", halfCloseReq)
		}

		// Respond to c1 with RequestDrainRequests=true and EOS=true; the filter
		// must ignore the drain request because EOS was already sent.
		resp := requestBodyResponseWithEOS(marshalStreamingRequest(t, reqBodyC1Mutated), true)
		resp.RequestDrainRequests = true
		if err := stream.Send(resp); err != nil {
			return err
		}

		// Verify the filter does not send a drain_complete message.
		if msg, err := stream.Recv(); err != io.EOF {
			return fmt.Errorf("proc server got %v (err: %v), want io.EOF", msg, err)
		}
		return nil
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			// Receive c1 (mutated by ExtProc) and EOF from client, then send s1.
			in, err := stream.Recv()
			if err != nil {
				return err
			}
			if got, want := string(in.GetPayload().GetBody()), reqBodyC1Mutated; got != want {
				return fmt.Errorf("backend server received unexpected request body %q, want %q", got, want)
			}
			if _, err := stream.Recv(); err != io.EOF {
				return fmt.Errorf("backend server received unexpected error %v, want io.EOF", err)
			}
			return stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: []byte(respBodyS1)},
			})
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			RequestBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode: v3procfilterpb.ProcessingMode_SKIP,
			ResponseBodyMode:   v3procfilterpb.ProcessingMode_NONE,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send c1 and immediately CloseSend so EOS is sent before ExtProc responds.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
		t.Fatalf("stream.Send(c1) failed: %v", err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}

	// Receive s1 (unprocessed by ExtProc since ResponseBodyMode is NONE).
	resp, err := stream.Recv()
	if err != nil {
		t.Fatalf("stream.Recv() failed: %v", err)
	}
	if got, want := string(resp.GetPayload().GetBody()), respBodyS1; got != want {
		t.Fatalf("Got response %q, want %q", got, want)
	}
	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() returned error: %v, want io.EOF", err)
	}
}

// TestBidirectionalDraining_RequestDrainIgnoredWhenRequestBodyModeNone tests
// the scenario where the external processor sends request_drain_requests while
// the request body mode is NONE. It verifies that the filter ignores the drain
// request and does not send a drain_complete message.
func (s) TestBidirectionalDraining_RequestDrainIgnoredWhenRequestBodyModeNone(t *testing.T) {
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive request headers.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("proc server got %v, want RequestHeaders", req)
		}

		// Respond to the request headers with RequestDrainRequests=true; the
		// filter must ignore the drain request because request messages are not
		// sent to the external processor.
		resp := requestHeadersResponse(nil, nil)
		resp.RequestDrainRequests = true
		if err := stream.Send(resp); err != nil {
			return err
		}

		// Verify the filter does not send a drain_complete message.
		if msg, err := stream.Recv(); err != io.EOF {
			return fmt.Errorf("proc server got %v (err: %v), want io.EOF", msg, err)
		}
		return nil
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			// Receive c1 (unprocessed by ExtProc since RequestBodyMode is NONE)
			// and EOF from client, then send s1.
			in, err := stream.Recv()
			if err != nil {
				return err
			}
			if got, want := string(in.GetPayload().GetBody()), reqBodyC1; got != want {
				return fmt.Errorf("backend server received unexpected request body %q, want %q", got, want)
			}
			if _, err := stream.Recv(); err != io.EOF {
				return fmt.Errorf("backend server received unexpected error %v, want io.EOF", err)
			}
			return stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: []byte(respBodyS1)},
			})
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:    v3procfilterpb.ProcessingMode_NONE,
			ResponseHeaderMode: v3procfilterpb.ProcessingMode_SKIP,
			ResponseBodyMode:   v3procfilterpb.ProcessingMode_NONE,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
		t.Fatalf("stream.Send(c1) failed: %v", err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}

	// Receive s1 (unprocessed by ExtProc since ResponseBodyMode is NONE).
	resp, err := stream.Recv()
	if err != nil {
		t.Fatalf("stream.Recv() failed: %v", err)
	}
	if got, want := string(resp.GetPayload().GetBody()), respBodyS1; got != want {
		t.Fatalf("Got response %q, want %q", got, want)
	}
	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() returned error: %v, want io.EOF", err)
	}
}

// TestBidirectionalDraining_ResponseDrainIgnoredAfterTrailers tests the scenario
// where the external processor sends request_drain_responses after the filter
// has already processed and sent response trailers. It verifies that the filter
// ignores the drain request and does not send a drain_complete message.
func (s) TestBidirectionalDraining_ResponseDrainIgnoredAfterTrailers(t *testing.T) {
	const respBodyS1Mutated = "s1_mutated"

	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive response body s1.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseBody() == nil {
			return fmt.Errorf("proc server got %v, want ResponseBody", req)
		}

		// Receive response trailers before responding to s1.
		trailerReq, err := stream.Recv()
		if err != nil {
			return err
		}
		if trailerReq.GetResponseTrailers() == nil {
			return fmt.Errorf("proc server got %v, want ResponseTrailers", trailerReq)
		}

		// Respond to s1 with RequestDrainResponses=true; the filter must ignore
		// the drain request because trailers were already sent.
		drainResp := responseBodyResponse(marshalStreamingResponse(t, respBodyS1Mutated))
		drainResp.RequestDrainResponses = true
		if err := stream.Send(drainResp); err != nil {
			return err
		}
		if err := stream.Send(responseTrailersResponse(nil, nil)); err != nil {
			return err
		}

		// Verify the filter does not send a drain_complete message.
		if msg, err := stream.Recv(); err != io.EOF {
			return fmt.Errorf("proc server got %v (err: %v), want io.EOF", msg, err)
		}
		return nil
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			// Receive c1 (unprocessed by ExtProc since RequestBodyMode is NONE)
			// and send s1, returning immediately so trailers are sent right after s1.
			in, err := stream.Recv()
			if err != nil {
				return err
			}
			if got, want := string(in.GetPayload().GetBody()), reqBodyC1; got != want {
				return fmt.Errorf("backend server received unexpected request body %q, want %q", got, want)
			}
			return stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: []byte(respBodyS1)},
			})
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SKIP,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_NONE,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send c1 and half-close.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
		t.Fatalf("stream.Send(c1) failed: %v", err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}

	// Receive s1 (mutated by ExtProc) and EOF.
	resp, err := stream.Recv()
	if err != nil {
		t.Fatalf("stream.Recv() failed: %v", err)
	}
	if got, want := string(resp.GetPayload().GetBody()), respBodyS1Mutated; got != want {
		t.Fatalf("Got response %q, want %q", got, want)
	}
	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() returned error: %v, want io.EOF", err)
	}
}

// TestBidirectionalDraining_ResponseDrainIgnoredAfterTrailersOnly tests the
// scenario where the external processor sends request_drain_responses in its
// reply to a Trailers-Only response, i.e. after the response direction has
// already ended on the ext_proc stream with response headers carrying
// end_of_stream. It verifies that the filter ignores the drain request, does
// not send a drain_complete message, and delivers the backend status with the
// mutated trailers.
func (s) TestBidirectionalDraining_ResponseDrainIgnoredAfterTrailersOnly(t *testing.T) {
	const respHeaderModified = "resp-header-modified"

	// The processor records in procErr whether the filter sent anything after
	// the Trailers-Only response. The test waits for that verdict because a
	// stray drain_complete may reach the processor after the RPC has completed.
	var procErr error
	procDone := make(chan struct{})
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		defer close(procDone)
		// Receive the Trailers-Only response, sent as response headers with
		// end_of_stream set.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if !req.GetResponseHeaders().GetEndOfStream() {
			return fmt.Errorf("proc server got %v, want ResponseHeaders with EndOfStream=true", req)
		}

		// Reply with RequestDrainResponses=true; the filter must ignore the
		// drain request because the response direction has already ended.
		resp := responseHeadersResponse(map[string]string{respHeaderModified: "true"}, nil)
		resp.RequestDrainResponses = true
		if err := stream.Send(resp); err != nil {
			return err
		}

		// Verify the filter does not send a drain_complete message.
		if msg, err := stream.Recv(); err != io.EOF {
			procErr = fmt.Errorf("proc server got %v (err: %v), want io.EOF", msg, err)
			return procErr
		}
		return nil
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			// Wait for the client message, then fail to send a Trailers-Only
			// response.
			if _, err := stream.Recv(); err != nil {
				return err
			}
			return status.Error(codes.Aborted, "intentional backend failure")
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SKIP,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_NONE,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
		t.Fatalf("stream.Send(c1) failed: %v", err)
	}

	// Recv should return the backend's Aborted status.
	if _, err := stream.Recv(); status.Code(err) != codes.Aborted {
		t.Fatalf("stream.Recv() returned error: %v, want Aborted", err)
	}
	// Verify the mutated trailers.
	if got := stream.Trailer().Get(respHeaderModified); len(got) != 1 || got[0] != "true" {
		t.Fatalf("Client received %s = %v, want [true]", respHeaderModified, got)
	}

	// Wait for the external processor to verify that no drain_complete message
	// was sent, even after the RPC completed.
	select {
	case <-procDone:
	case <-ctx.Done():
		t.Fatal("Timed out waiting for the external processor to finish")
	}
	if procErr != nil {
		t.Fatalf("External processor failed: %v", procErr)
	}
}

// TestBidirectionalDraining_ResponseDrain_TrailersBeforeDrainComplete tests the
// scenario where the backend finishes the RPC after the external processor has
// requested a response drain, but before the processor has echoed
// drain_complete. It verifies that the filter keeps the processor stream open
// until the drain completes, accepts the drain_complete echo, delivers the
// response mutated by the processor, and completes the RPC with OK.
//
// A response drain skips sending trailers to the processor, but the filter
// must not treat the response direction as finished until it receives
// drain_complete: until then, the processor may still send response bodies,
// including the drain_complete echo itself. Per the ext_proc drain protocol,
// the data plane must not pass upstream data, including trailers, downstream
// until it sees drain_complete.
func (s) TestBidirectionalDraining_ResponseDrain_TrailersBeforeDrainComplete(t *testing.T) {
	const respBodyS1Mutated = "s1_mutated"

	// The processor closes this channel to let the backend finish the RPC. It is
	// closed only after the filter has started the response drain, so the
	// backend's trailers reach the filter while the drain is in progress.
	finishBackend := make(chan struct{})

	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive response body s1, and reply with a mutated s1 that also
		// requests a response drain.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseBody() == nil {
			return fmt.Errorf("proc server got %v, want ResponseBody", req)
		}
		drainResp := responseBodyResponse(marshalStreamingResponse(t, respBodyS1Mutated))
		drainResp.RequestDrainResponses = true
		if err := stream.Send(drainResp); err != nil {
			return err
		}

		// The filter acknowledges the drain request with drain_complete,
		// meaning it has stopped sending response bodies to the processor.
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if !req.GetResponseBody().GetDrainComplete() {
			return fmt.Errorf("proc server got %v, want ResponseBody with drain_complete", req)
		}

		// Let the backend finish, and hold back the drain_complete echo long
		// enough for the backend's trailers to reach the filter. The filter must
		// keep the processor stream open meanwhile, because the drain is not
		// complete until the processor echoes drain_complete. A premature
		// half-close shows up here as Recv() returning io.EOF.
		close(finishBackend)
		recvErrCh := make(chan error, 1)
		go func() {
			_, err := stream.Recv()
			recvErrCh <- err
		}()
		select {
		case err := <-recvErrCh:
			return fmt.Errorf("proc server Recv() returned %v before drain_complete was echoed, want the stream to stay open", err)
		case <-time.After(defaultTestShortTimeout):
		}

		// Echo drain_complete to finish the drain. This is a response body
		// message, which the filter must accept even though it has already read
		// the backend's trailers.
		if err := stream.Send(responseBodyDrainCompleteResponse()); err != nil {
			return err
		}

		// Both directions are now complete, so the filter half-closes the
		// stream.
		if err := <-recvErrCh; err != io.EOF {
			return fmt.Errorf("proc server Recv() returned %v, want io.EOF", err)
		}
		return nil
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			in, err := stream.Recv()
			if err != nil {
				return err
			}
			if got, want := string(in.GetPayload().GetBody()), reqBodyC1; got != want {
				return fmt.Errorf("backend server received unexpected request body %q, want %q", got, want)
			}
			if err := stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: []byte(respBodyS1)},
			}); err != nil {
				return err
			}
			<-finishBackend
			return nil
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SKIP,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_NONE,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send c1 and half-close.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
		t.Fatalf("stream.Send(c1) failed: %v", err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}

	// Receive s1 as mutated by ExtProc: the processor's reply to a response
	// body sent before the drain must still be delivered.
	resp, err := stream.Recv()
	if err != nil {
		t.Fatalf("stream.Recv() failed: %v", err)
	}
	if got, want := string(resp.GetPayload().GetBody()), respBodyS1Mutated; got != want {
		t.Fatalf("Got response %q, want %q", got, want)
	}

	// The RPC must end with the backend's OK status, not an Internal error from
	// the filter.
	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() returned error: %v, want io.EOF", err)
	}
}

// TestBidirectionalDraining_ResponseDrainBeforeResponseHeaders tests the
// scenario where the external processor sends request_drain_responses in its
// request headers response, before the backend has sent response headers. A
// response drain covers only response bodies and trailers, so it verifies that
// the filter still sends the response headers to the processor and applies its
// mutation, sends its drain_complete marker right after them, and never sends
// the response trailers. The backend response and trailers reach the client
// unmodified.
func (s) TestBidirectionalDraining_ResponseDrainBeforeResponseHeaders(t *testing.T) {
	const (
		respHeaderKey  = "x-drain-test"
		respHeaderVal  = "1"
		respTrailerKey = "x-resp-trailer"
		respTrailerVal = "trailer-val"
	)

	// The processor records in procErr whether the filter sent anything after
	// the drain handshake. The test waits for that verdict because stray
	// response trailers may reach the processor after the RPC has completed.
	var procErr error
	procDone := make(chan struct{})
	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		defer close(procDone)
		// Receive request headers, and request a response drain in the reply,
		// before any response headers exist.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestHeaders() == nil {
			return fmt.Errorf("proc server got %v, want RequestHeaders", req)
		}
		resp := requestHeadersResponse(nil, nil)
		resp.RequestDrainResponses = true
		if err := stream.Send(resp); err != nil {
			return err
		}

		// The response headers are still sent, ahead of the drain_complete marker.
		// Mutate them to verify that the filter applies the reply.
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if req.GetResponseHeaders() == nil {
			return fmt.Errorf("proc server got %v, want ResponseHeaders", req)
		}
		if err := stream.Send(responseHeadersResponse(map[string]string{respHeaderKey: respHeaderVal}, nil)); err != nil {
			return err
		}

		// The drain_complete marker, a response body event, follows the response
		// headers. Echo it to complete the drain.
		req, err = stream.Recv()
		if err != nil {
			return err
		}
		if !req.GetResponseBody().GetDrainComplete() {
			return fmt.Errorf("proc server got %v, want ResponseBody with DrainComplete=true", req)
		}
		if err := stream.Send(responseBodyDrainCompleteResponse()); err != nil {
			return err
		}

		// Both directions are now complete, so the filter half-closes the
		// stream. Verify that it does so without sending the response trailers.
		if msg, err := stream.Recv(); err != io.EOF {
			procErr = fmt.Errorf("proc server got %v (err: %v), want io.EOF", msg, err)
			return procErr
		}
		return nil
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			// Send s1 and finish with OK and trailers.
			stream.SetTrailer(metadata.Pairs(respTrailerKey, respTrailerVal))
			return stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: []byte(respBodyS1)},
			})
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:   v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:     v3procfilterpb.ProcessingMode_NONE,
			ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SEND,
			ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}

	// The response headers carry the processor's mutation, confirming that
	// they were sent to it despite the earlier drain request.
	md, err := stream.Header()
	if err != nil {
		t.Fatalf("stream.Header() failed: %v", err)
	}
	if got := md.Get(respHeaderKey); len(got) != 1 || got[0] != respHeaderVal {
		t.Fatalf("stream.Header() returned %s = %v, want [%s]", respHeaderKey, got, respHeaderVal)
	}

	// Receive s1 and the trailers, both of which bypassed ExtProc unmodified.
	resp, err := stream.Recv()
	if err != nil {
		t.Fatalf("stream.Recv() failed: %v", err)
	}
	if got, want := string(resp.GetPayload().GetBody()), respBodyS1; got != want {
		t.Fatalf("Got response %q, want %q", got, want)
	}
	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() returned error: %v, want io.EOF", err)
	}
	if got := stream.Trailer().Get(respTrailerKey); len(got) != 1 || got[0] != respTrailerVal {
		t.Fatalf("stream.Trailer() returned %s = %v, want [%s]", respTrailerKey, got, respTrailerVal)
	}

	// Wait for the external processor to verify that it never received the
	// response trailers.
	select {
	case <-procDone:
	case <-ctx.Done():
		t.Fatal("Timed out waiting for the external processor to finish")
	}
	if procErr != nil {
		t.Fatalf("External processor failed: %v", procErr)
	}
}

// TestBidirectionalDraining_TerminationWithoutDrainFails tests the scenario
// where the external processor stream terminates with OK status after receiving
// a request or response body message without initiating a drain sequence, even
// when failure_mode_allow is true. It verifies that the filter treats this
// unexpected termination as an error and fails the RPC with status code
// Internal.
func (s) TestBidirectionalDraining_TerminationWithoutDrainFails(t *testing.T) {
	tests := []struct {
		name           string
		processingMode *v3procfilterpb.ProcessingMode
		wantErrSubstr  string
	}{
		{
			name: "request_body",
			processingMode: &v3procfilterpb.ProcessingMode{
				RequestHeaderMode: v3procfilterpb.ProcessingMode_SKIP,
				RequestBodyMode:   v3procfilterpb.ProcessingMode_GRPC,
			},
			wantErrSubstr: "external processor stream terminated with OK status before completing request body drain",
		},
		{
			name: "response_body",
			processingMode: &v3procfilterpb.ProcessingMode{
				RequestHeaderMode:   v3procfilterpb.ProcessingMode_SKIP,
				RequestBodyMode:     v3procfilterpb.ProcessingMode_NONE,
				ResponseHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
				ResponseBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
				ResponseTrailerMode: v3procfilterpb.ProcessingMode_SEND,
			},
			wantErrSubstr: "external processor stream terminated with OK status before completing response body drain",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
				// Receive the body message and return nil (closing stream with OK
				// status) without initiating a drain handshake.
				_, err := stream.Recv()
				return err
			})

			stub := stubserver.StartTestService(t, &stubserver.StubServer{
				FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
					if _, err := stream.Recv(); err != nil {
						return err
					}
					if err := stream.Send(&testpb.StreamingOutputCallResponse{
						Payload: &testpb.Payload{Body: []byte(respBodyS1)},
					}); err != nil {
						return err
					}
					_, err := stream.Recv()
					return err
				},
			})
			defer stub.Stop()

			cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
				ProcessingMode:   tc.processingMode,
				FailureModeAllow: true,
			}, stub.Address)
			if err != nil {
				t.Fatalf("Failed to dial: %v", err)
			}
			defer cc.Close()

			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			client := testgrpc.NewTestServiceClient(cc)
			stream, err := client.FullDuplexCall(ctx)
			if err != nil {
				t.Fatalf("FullDuplexCall() failed: %v", err)
			}

			if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
				t.Fatalf("stream.Send() failed: %v", err)
			}

			// Expect the RPC to fail with Internal and the expected drain error
			// message even though failure_mode_allow is true.
			_, err = stream.Recv()
			if got, want := status.Code(err), codes.Internal; got != want || !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("stream.Recv() returned error %v (code %v), want code %v containing %q", err, got, want, tc.wantErrSubstr)
			}
		})
	}
}

// TestBidirectionalDraining_EarlyRequestDrainWaitsForDrainComplete tests the
// scenario where the external processor requests a request drain in its
// request headers response, before the client has sent any message. Verifies
// that a subsequent client message is not sent on the dataplane stream until
// the external processor echoes drain_complete.
func (s) TestBidirectionalDraining_EarlyRequestDrainWaitsForDrainComplete(t *testing.T) {
	gotDrainComplete := make(chan struct{})
	sendDrainComplete := make(chan struct{})
	extProcAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Request a drain in the request headers response.
		if _, err := stream.Recv(); err != nil {
			return err
		}
		resp := requestHeadersResponse(nil, nil)
		resp.RequestDrainRequests = true
		if err := stream.Send(resp); err != nil {
			return err
		}
		// Receive the filter's drain_complete, and echo it only when signaled.
		if _, err := stream.Recv(); err != nil {
			return err
		}
		close(gotDrainComplete)
		<-sendDrainComplete
		return stream.Send(requestBodyDrainCompleteResponse())
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			for {
				if _, err := stream.Recv(); err != nil {
					if err == io.EOF {
						return nil
					}
					return err
				}
			}
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, extProcAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode: v3procfilterpb.ProcessingMode_SEND,
			RequestBodyMode:   v3procfilterpb.ProcessingMode_GRPC,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("setupTestClient() failed: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	stream, err := testgrpc.NewTestServiceClient(cc).FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}
	// Wait for proc server to receive drain complete to ensure no messages are
	// sent before that.
	select {
	case <-gotDrainComplete:
	case <-ctx.Done():
		t.Fatal("Timeout waiting for the filter to send drain_complete")
	}

	// Send should be blocked until the external processor echoes drain_complete.
	sendDone := make(chan error, 1)
	go func() {
		sendDone <- stream.Send(&testpb.StreamingOutputCallRequest{})
	}()
	select {
	case <-sendDone:
		t.Fatal("stream.Send() completed before the external processor echoed drain_complete")
	case <-time.After(defaultTestShortTimeout):
	}

	close(sendDrainComplete)
	select {
	case err := <-sendDone:
		if err != nil {
			t.Fatalf("stream.Send() failed: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("Timeout waiting for stream.Send() to complete")
	}
}

// TestBidirectionalDraining_EndOfStreamDuringRequestDrain tests the scenario
// where the external processor requests a request drain and then, instead of
// sending drain_complete, echoes the last client message with end_of_stream
// set while a client Send is blocked on the drain. Verifies that the blocked
// message is discarded and the RPC completes normally.
func (s) TestBidirectionalDraining_EndOfStreamDuringRequestDrain(t *testing.T) {
	drainCompleteReceived := make(chan struct{})
	sendEndOfStream := make(chan struct{})

	lisAddr, _ := startTestExtProcessor(t, func(stream v3procservicegrpc.ExternalProcessor_ProcessServer) error {
		// Receive c1 and initiate request drain.
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		if req.GetRequestBody() == nil {
			return fmt.Errorf("proc server got %v, want RequestBody", req)
		}
		if err := stream.Send(&v3procservicepb.ProcessingResponse{RequestDrainRequests: true}); err != nil {
			return err
		}

		// Receive the filter's drain_complete.
		drainReq, err := stream.Recv()
		if err != nil {
			return err
		}
		if !drainReq.GetRequestBody().GetDrainComplete() {
			return fmt.Errorf("proc server got %v, want RequestBody with DrainComplete=true", drainReq)
		}
		close(drainCompleteReceived)

		// End the request direction by echoing c1 with end_of_stream set,
		// instead of sending drain_complete.
		<-sendEndOfStream
		if err := stream.Send(requestBodyResponseWithEOS(req.GetRequestBody().GetBody(), true)); err != nil {
			return err
		}
		for {
			if _, err := stream.Recv(); err != nil {
				return nil
			}
		}
	})

	stub := stubserver.StartTestService(t, &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			// Receive c1 and the half-close; c2 is discarded by the filter.
			in, err := stream.Recv()
			if err != nil {
				return err
			}
			if got, want := string(in.GetPayload().GetBody()), reqBodyC1; got != want {
				return fmt.Errorf("backend server received unexpected request body %q, want %q", got, want)
			}
			if _, err := stream.Recv(); err != io.EOF {
				return fmt.Errorf("backend server received unexpected error %v, want io.EOF", err)
			}
			return stream.Send(&testpb.StreamingOutputCallResponse{
				Payload: &testpb.Payload{Body: []byte(respBodyS1)},
			})
		},
	})
	defer stub.Stop()

	cc, err := setupTestClient(t, lisAddr, &v3procfilterpb.ExternalProcessor{
		ProcessingMode: &v3procfilterpb.ProcessingMode{
			RequestHeaderMode:  v3procfilterpb.ProcessingMode_SKIP,
			RequestBodyMode:    v3procfilterpb.ProcessingMode_GRPC,
			ResponseHeaderMode: v3procfilterpb.ProcessingMode_SKIP,
			ResponseBodyMode:   v3procfilterpb.ProcessingMode_NONE,
		},
	}, stub.Address)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}

	// Send c1, which triggers the request drain.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC1)}}); err != nil {
		t.Fatalf("stream.Send(c1) failed: %v", err)
	}
	select {
	case <-drainCompleteReceived:
	case <-ctx.Done():
		t.Fatalf("Timed out waiting for drain_complete on processor stream")
	}

	// c2 should be blocked because drain_complete has been sent by the filter,
	// until the external processor ends the request direction.
	sendDone := make(chan error, 1)
	go func() {
		sendDone <- stream.Send(&testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte(reqBodyC2)}})
	}()
	select {
	case <-sendDone:
		t.Fatal("stream.Send(c2) completed before the external processor ended the request direction")
	case <-time.After(defaultTestShortTimeout):
	}

	// c2 is discarded once the external processor sends end_of_stream.
	close(sendEndOfStream)
	select {
	case err := <-sendDone:
		if err != nil {
			t.Fatalf("stream.Send(c2) failed: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("Timeout waiting for stream.Send(c2) to complete")
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}

	// Receive s1 (unprocessed by ExtProc since ResponseBodyMode is NONE).
	resp, err := stream.Recv()
	if err != nil {
		t.Fatalf("stream.Recv() failed: %v", err)
	}
	if got, want := string(resp.GetPayload().GetBody()), respBodyS1; got != want {
		t.Fatalf("Got response %q, want %q", got, want)
	}
	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() returned error: %v, want io.EOF", err)
	}
}
