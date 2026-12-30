package controlapi

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/requestset"
)

func (h *Handler) authorizeTarget(w http.ResponseWriter, r *http.Request, leaseID string) {
	if h.control == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "目标授权服务尚未就绪")
		return
	}
	var input executioncontrol.TargetRequest
	if !decode(w, r, &input) {
		return
	}
	if !token(input.ExecutionID) || input.Generation <= 0 || input.SpecDigest == "" || !token(input.ClusterID) {
		fail(w, r, 400, "INVALID_ARGUMENT", "目标访问参数无效")
		return
	}
	if input.Operation || input.SecretRead {
		if input.ScanRead || input.StructuredRead || input.Operation && input.SecretRead || input.RequestSetVersion != 0 || input.Path == "" || input.Method == "" || input.PodUID != "" || input.Container != "" || input.ArgvDigest != "" {
			fail(w, r, 400, "INVALID_ARGUMENT", "变更访问绑定无效")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		decision, err := h.control.AuthorizeTarget(ctx, leaseID, input)
		if err != nil {
			runtimeFailure(w, r, err)
			return
		}
		reply(w, r, 200, decision, nil)
		return
	}
	if input.ScanRead {
		if input.RequestSetVersion != 0 || input.StructuredRead || input.Method != "GET" || input.Path == "" || input.PodUID != "" || input.Container != "" || input.ContainerID != "" || input.ArgvDigest != "" || input.InvolvedUID != "" {
			fail(w, r, 400, "INVALID_ARGUMENT", "扫描请求事实无效")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		decision, err := h.control.AuthorizeTarget(ctx, leaseID, input)
		if err != nil {
			if errors.Is(err, executioncontrol.ErrAccessDenied) {
				fail(w, r, 403, "PERMISSION_DENIED", "扫描读取未通过当前授权")
			} else {
				storeFailure(w, r, err)
			}
			return
		}
		reply(w, r, 200, decision, nil)
		return
	}
	if input.RequestSetVersion != 0 || input.StructuredRead {
		// 受控只读请求集：发现请求只有 Path，业务请求必须有资源与动词。
		if (input.StructuredRead && (input.RequestSetVersion != 0 || input.Path == "")) || (!input.StructuredRead && input.RequestSetVersion != requestset.Version) || input.Method != "GET" ||
			(input.Path == "" && (input.Resource == "" || input.Verb == "")) ||
			input.PodUID != "" || input.Container != "" || input.ContainerID != "" || input.ArgvDigest != "" ||
			input.InvolvedUID != "" {
			fail(w, r, 400, "INVALID_ARGUMENT", "请求集事实无效")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		decision, err := h.control.AuthorizeTarget(ctx, leaseID, input)
		if err != nil {
			if errors.Is(err, executioncontrol.ErrAccessDenied) {
				fail(w, r, 403, "PERMISSION_DENIED", "当前目标访问未通过授权复核")
			} else {
				storeFailure(w, r, err)
			}
			return
		}
		reply(w, r, 200, decision, nil)
		return
	}
	if input.Resource == "" || input.Verb == "" {
		fail(w, r, 400, "INVALID_ARGUMENT", "目标访问参数无效")
		return
	}
	if (input.InvolvedUID != "" || input.Resource == "events" && input.Verb == "list") &&
		(input.Subresource != "" || input.Group != "" || input.Resource != "events" || input.Verb != "list" ||
			!token(input.Namespace) || input.Name != "" || (input.InvolvedUID != "" && !token(input.InvolvedUID))) {
		fail(w, r, 400, "INVALID_ARGUMENT", "事件查询的命名空间或对象绑定无效")
		return
	}
	if input.Subresource != "" {
		// A container instance ID may carry a runtime scheme prefix such as
		// "containerd://", so only an empty or oversized value is rejected.
		if input.Subresource != "exec" || input.Group != "" || input.Resource != "pods" || (input.Verb != "create" && input.Verb != "get") || !token(input.Namespace) || !token(input.Name) || !token(input.PodUID) || !token(input.Container) || input.ContainerID == "" || len(input.ContainerID) > 256 || strings.ContainsAny(input.ContainerID, "\x00\r\n\t ") || !token(input.ArgvDigest) {
			fail(w, r, 400, "INVALID_ARGUMENT", "exec 目标绑定参数无效")
			return
		}
	} else if input.PodUID != "" || input.Container != "" || input.ContainerID != "" || input.ArgvDigest != "" {
		fail(w, r, 400, "INVALID_ARGUMENT", "非 exec 目标不得携带 exec 绑定")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	decision, err := h.control.AuthorizeTarget(ctx, leaseID, input)
	if err != nil {
		if errors.Is(err, executioncontrol.ErrAccessDenied) {
			fail(w, r, 403, "PERMISSION_DENIED", "当前目标访问未通过授权复核")
		} else {
			storeFailure(w, r, err)
		}
		return
	}
	reply(w, r, 200, decision, nil)
}

func (h *Handler) admitTargetDispatch(w http.ResponseWriter, r *http.Request, identity Identity, leaseID string) {
	if h.control == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "目标授权服务尚未就绪")
		return
	}
	var input executioncontrol.DispatchAdmission
	if !decode(w, r, &input) {
		return
	}
	digest, err := hex.DecodeString(input.BodyDigest)
	if err != nil || len(digest) != 32 || !token(input.PermitID) || !token(input.DispatchID) || !token(input.ExecutionID) || input.Generation <= 0 || input.SpecDigest == "" {
		fail(w, r, 400, "INVALID_ARGUMENT", "派发参数无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	decision, err := h.control.AdmitTargetDispatch(ctx, leaseID, holderID(identity), input)
	if err != nil {
		if errors.Is(err, executioncontrol.ErrAccessDenied) {
			fail(w, r, 403, "PERMISSION_DENIED", "派发未通过授权复核")
		} else {
			storeFailure(w, r, err)
		}
		return
	}
	reply(w, r, 200, decision, nil)
}
