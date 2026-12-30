package operationplan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"github.com/k8s-ai/k8s-ai/internal/model"
)

func Digest(request model.OperationRequest) string {
	raw, _ := json.Marshal(request)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
