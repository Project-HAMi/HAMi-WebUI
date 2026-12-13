package promtest

import "testing"

func TestExtractVectorLeavesDetectsBareAndBracedLeaves(t *testing.T) {
	t.Run("scoped braced expressions pass", func(t *testing.T) {
		q := `sum by (node) (label_replace({__name__=~"DCGM_FI_DEV_GPU_UTIL",env="prod",k8s_cluster="a"}, "k", "v", "src", "(.*)")) / on (node) group_right (pod) (up{env="prod",k8s_cluster="a"}[5m])`
		AssertEveryLeafScoped(t, "complex", q, 2, `env="prod"`, `k8s_cluster="a"`)
	})

	t.Run("bare leaf after braced leaf is caught", func(t *testing.T) {
		leaves, err := ExtractVectorLeaves(`scoped{cluster="a"} or up`)
		if err != nil {
			t.Fatalf("ExtractVectorLeaves error: %v", err)
		}
		if len(leaves) != 2 || leaves[0] != `{cluster="a"}` || leaves[1] != "" {
			t.Fatalf("leaves = %#v, want [\"{cluster=\\\"a\\\"}\" \"\"]", leaves)
		}
	})

	t.Run("bare leaf inside aggregation is caught", func(t *testing.T) {
		leaves, err := ExtractVectorLeaves(`count(up) or vector(0)`)
		if err != nil {
			t.Fatalf("ExtractVectorLeaves error: %v", err)
		}
		if len(leaves) != 1 || leaves[0] != "" {
			t.Fatalf("leaves = %#v, want [\"\"]", leaves)
		}
	})

	t.Run("prefixed label name does not satisfy exact matcher check", func(t *testing.T) {
		if selectorHasMatcher(`{env="prod",exported_k8s_cluster="sh-01"}`, `k8s_cluster="sh-01"`) {
			t.Fatal("selectorHasMatcher matched prefixed label exported_k8s_cluster")
		}
		if !selectorHasMatcher(`{env="prod",k8s_cluster="sh-01"}`, `k8s_cluster="sh-01"`) {
			t.Fatal("selectorHasMatcher missed exact matcher k8s_cluster")
		}
	})
}
