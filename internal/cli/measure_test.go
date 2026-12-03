package cli

import "testing"

func TestSummarizeMSComputesPercentilesAndSpread(t *testing.T) {
	st := summarizeMS([]float64{500, 100, 300, 200, 400})
	if st.N != 5 || st.MinMS != 100 || st.P50MS != 300 || st.MaxMS != 500 || st.SpreadMS != 400 {
		t.Fatalf("unexpected latency stats: %+v", st)
	}
	if st.P95MS != 480 {
		t.Fatalf("expected linear p95=480, got %+v", st)
	}
}
