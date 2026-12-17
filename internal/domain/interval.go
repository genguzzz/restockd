package domain

// AlignInterval 把轮询间隔（秒）规约到能对齐时间网格的最近取值，让每一轮都落在固定的整分 / 整点时刻：
// 不足 1 分钟取 60 的约数（1、2、3、4、5、6、10、12、15、20、30 秒），1 分钟到 1 小时取整除 60 的分钟数，
// 更长取整除 24 的小时数。与两个取值等距时取较短的；0 或负数（未设置）原样返回。
func AlignInterval(sec int) int {
	if sec <= 0 {
		return sec
	}
	unit, period := 1, 60
	switch {
	case sec >= 3600:
		unit, period = 3600, 24
	case sec >= 60:
		unit, period = 60, 60
	}
	best := unit
	for n := 1; n <= period; n++ {
		if period%n != 0 {
			continue
		}
		if candidate := n * unit; abs(sec-candidate) < abs(sec-best) {
			best = candidate
		}
	}
	return best
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
