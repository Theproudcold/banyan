package worker

import "os"

func hardwareUUID() string {
	data, _ := os.ReadFile("/sys/class/dmi/id/product_uuid")
	return string(data)
}
