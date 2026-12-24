package mysql

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	driver "github.com/go-sql-driver/mysql"
	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx/v2/protocol"
)

var simpleName = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// 表名由 SDK 的市场简称和证券品类决定。未注册的自定义市场没有品类信息。
// 市场和代码仍保留在主键中，区分同一表内的不同路由及原始拼写。
func series(c model.Code) (string, error) {
	if err := validCode(c); err != nil {
		return "", err
	}
	market, kind := c.Market.String(), protocol.SecurityOther
	if _, known := c.Market.Exchange(); known {
		i, err := c.Instrument()
		if err != nil {
			return "", err
		}
		market, kind = i.Exchange.String(), i.Kind()
	}
	prefix := market + "_" + string(kind)
	// 不把任意市场名直接拼成 SQL。为特殊字符和超长名称生成稳定的短标识。
	if !simpleName.MatchString(prefix) || len(prefix)+len("_minute_0000") > 64 {
		sum := sha256.Sum256([]byte(prefix))
		prefix = fmt.Sprintf("x%x", sum[:16])
	}
	return prefix, nil
}

func dayTable(c model.Code) (string, error) {
	prefix, err := series(c)
	if err != nil {
		return "", err
	}
	return prefix + "_day", nil
}

func minuteTable(prefix string, year int) string {
	return fmt.Sprintf("%s_minute_%04d", prefix, year)
}

func quote(name string) string { return "`" + strings.ReplaceAll(name, "`", "``") + "`" }

// 只有直接查询尚未创建的行情表时才把缺表视为空。写事务和公共表错误原样返回。
func (s *Store) missingTable(table string, err error) bool {
	var e *driver.MySQLError
	if errors.As(err, &e) && e.Number == 1146 {
		s.ready.Delete(table)
		return true
	}
	return false
}

// 跨年及开区间查询只读取现存年表。每次重新发现，避免漏掉其他进程的新表。
func minuteTables(tx *sql.Tx, prefix, start, end string) ([]string, error) {
	base := prefix + "_minute_"
	pattern := strings.ReplaceAll(base, "_", "!_") + "____"
	rows, err := tx.Query(`SELECT table_name FROM information_schema.tables
 WHERE table_schema=DATABASE() AND table_name LIKE ? ESCAPE '!'`, pattern)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		y, ok := strings.CutPrefix(name, base)
		if !ok || len(y) != 4 || start != "" && y < start[:4] || end != "" && y > end[:4] {
			continue
		}
		year, err := strconv.Atoi(y)
		if err != nil || year < 1 || name != minuteTable(prefix, year) {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names, rows.Err()
}
