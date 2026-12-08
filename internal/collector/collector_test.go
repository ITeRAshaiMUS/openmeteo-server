package collector

import "testing"

func TestWeatherCodes(t *testing.T) {
	three, half := 3.0, 2.6
	out := weatherCodes([]*float64{&three, nil, &half})
	if *out[0] != 3 || out[1] != nil || *out[2] != 3 || weatherCodes(nil) != nil {
		t.Fatal(out)
	}
}
