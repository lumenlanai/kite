package relaytest

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/lumenlanai/kite/relay/relaytest/testfixture"
)

// 测试库版本守门：连到的 MySQL 不是生产版本就让测试失败（不是跳过）。
//
// 缘由：测试库曾经随手起 8.4 的库，注销清理的 SQL 在 8.4 上通过、在 CI 与生产的 8.0.13 上报
// Error 1267（字符集排序规则冲突），一直到 release → main 的全量 CI 才暴露——同类事故不止一次。
// 版本不再靠人记：
//   - 生产版本只写在仓根 deployments/mysql-version 一处（CI 服务容器标签、脚本里的镜像标签、
//     文档示例由 scripts/guards/g_m1_mysql_version.py 对照它，对不上 CI 就红）；
//   - 所有测试库 DSN 都经 MySQLDSN(t) 取，取到时第一次连库读一次
//     SELECT VERSION()，与生产版本不符就 t.Fatalf，并给出起 8.0.13 容器的一行命令；
//   - 做跨版本对照时设 KITE_TEST_DB_ALLOW_VERSION_MISMATCH=1：放行，每个测试进程向 stderr 打一行
//     醒目警告，结果不算证据。CI 里禁止设置这个开关（G-M1 检查 .github/）。
const (
	MySQLDSNEnv            = "KITE_TEST_DB_DSN"
	mysqlAllowMismatchEnv  = "KITE_TEST_DB_ALLOW_VERSION_MISMATCH"
	prodMySQLVersionSource = "deployments/mysql-version"
)

var mysqlVersionPattern = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

// prodMySQLVersion 读生产 MySQL 版本；文件缺失或格式不对是仓库问题，不是环境问题，直接失败。
func prodMySQLVersion(t testing.TB) string {
	t.Helper()
	raw, err := os.ReadFile(testfixture.RepoPath(t, prodMySQLVersionSource))
	if err != nil {
		t.Fatalf("读不到生产 MySQL 版本（%s）: %v", prodMySQLVersionSource, err)
	}
	v := strings.TrimSpace(string(raw))
	if !mysqlVersionPattern.MatchString(v) {
		t.Fatalf("%s 内容应是 x.y.z，当前 %q", prodMySQLVersionSource, v)
	}
	return v
}

// mysqlVersionNumber 取 SELECT VERSION() 的数字部分：官方镜像回 "8.0.13"，
// 带后缀的构建回 "8.0.13-log" / "8.0.13-debug"，后缀不参与比较。
func mysqlVersionNumber(raw string) string {
	v := strings.TrimSpace(raw)
	if i := strings.IndexAny(v, "-+ "); i >= 0 {
		v = v[:i]
	}
	return v
}

// mysqlVersionMismatchMessage 是失败文案，也是对「怎么起对的库」的唯一说明。
func mysqlVersionMismatchMessage(got, want string) string {
	return fmt.Sprintf("测试库 MySQL 版本是 %s，生产与 CI 是 %s——在别的版本上通过不算证据。\n"+
		"起一个对的库：docker run -d --rm --name kite-test-mysql -e MYSQL_ROOT_PASSWORD=test -p 33000:3306 mysql:%s\n"+
		"  然后 %s='root:test@tcp(127.0.0.1:33000)/kite_test?parseTime=true&multiStatements=true'\n"+
		"只想做跨版本对照（结果不算证据）：设 %s=1", got, want, want, MySQLDSNEnv, mysqlAllowMismatchEnv)
}

type mysqlVersionGate struct {
	mu      sync.Mutex
	results map[string]string // dsn → 失败原因；空串 = 通过
	warned  sync.Once
	// 注入点：生产里读真库，反向用例里换成假的。
	queryVersion func(dsn string) (string, error)
	warn         func(msg string)
}

var testMySQLGate = &mysqlVersionGate{
	results:      map[string]string{},
	queryVersion: queryMySQLVersion,
	warn:         func(msg string) { fmt.Fprintln(os.Stderr, msg) },
}

func queryMySQLVersion(dsn string) (string, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return "", err
	}
	defer db.Close()
	db.SetConnMaxLifetime(10 * time.Second)
	var v string
	if err := db.QueryRow("SELECT VERSION()").Scan(&v); err != nil {
		return "", err
	}
	return v, nil
}

// check 每个 DSN 只真连一次，结果缓存；不符（且没开对照开关）时每个调用方都 Fatalf。
func (g *mysqlVersionGate) check(t testing.TB, dsn, want string, allowMismatch bool) {
	t.Helper()
	g.mu.Lock()
	failure, seen := g.results[dsn]
	if !seen {
		got, err := g.queryVersion(dsn)
		switch {
		case err != nil:
			failure = fmt.Sprintf("读测试库 MySQL 版本失败: %v", err)
		case mysqlVersionNumber(got) != want && allowMismatch:
			g.warned.Do(func() {
				g.warn(fmt.Sprintf("\n!!!!!! %s=1：测试库是 MySQL %s，生产是 %s。本次结果只作跨版本对照，不算证据 !!!!!!\n",
					mysqlAllowMismatchEnv, got, want))
			})
		case mysqlVersionNumber(got) != want:
			failure = mysqlVersionMismatchMessage(got, want)
		}
		g.results[dsn] = failure
	}
	g.mu.Unlock()
	if failure != "" {
		t.Fatal(failure)
	}
}

func mysqlAllowMismatchSet() bool { return os.Getenv(mysqlAllowMismatchEnv) == "1" }

// MySQLDSN 返回测试库 DSN；没设就跳过（本地不带库时的既有行为），设了就先过版本守门。
// 仓内所有测试库入口都走这里，不要自己 os.Getenv(MySQLDSNEnv)（G-M1 会拦）。
func MySQLDSN(t testing.TB) string {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv(MySQLDSNEnv))
	if dsn == "" {
		t.Skip("未设 " + MySQLDSNEnv + "，跳过 mysql 集成测试（本地 docker mysql:" + prodMySQLVersion(t) + " 自验时设置）")
	}
	testMySQLGate.check(t, dsn, prodMySQLVersion(t), mysqlAllowMismatchSet())
	return packageDSN(t, dsn)
}

// requireMySQLDSN is for explicitly selected integration branches: absence fails.
func RequireMySQLDSN(t testing.TB) string {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv(MySQLDSNEnv))
	if dsn == "" {
		t.Fatal("selected MySQL integration requires " + MySQLDSNEnv)
	}
	testMySQLGate.check(t, dsn, prodMySQLVersion(t), mysqlAllowMismatchSet())
	return packageDSN(t, dsn)
}
func MySQLConfigured() bool { return strings.TrimSpace(os.Getenv(MySQLDSNEnv)) != "" }

func moduleRoot(t testing.TB) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("relaytest: module root not found")
		}
		dir = parent
	}
}

var nonDatabaseName = regexp.MustCompile(`[^a-z0-9]+`)
var testDatabases testfixture.DatabaseCreations

func packageDSN(t testing.TB, dsn string) string {
	t.Helper()
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("relaytest: invalid MySQL DSN: %v", err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(moduleRoot(t), wd)
	if err != nil {
		t.Fatal(err)
	}
	rel = filepath.ToSlash(rel)
	name := cfg.DBName + "_" + strings.Trim(nonDatabaseName.ReplaceAllString(strings.ToLower(rel), "_"), "_")
	if len(name) > 64 {
		digest := sha256.Sum256([]byte(rel))
		name = name[:55] + "_" + hex.EncodeToString(digest[:4])
	}
	cfg.DBName = ""
	serverDSN := cfg.FormatDSN()
	err = testDatabases.Once(serverDSN, name, func() error {
		return createTestDatabase(t.Context(), serverDSN, name)
	})
	if err != nil {
		t.Fatalf("relaytest: 建测试库 %s 失败（账号需要 CREATE 权限）: %v", name, err)
	}

	cfg.DBName = name
	return cfg.FormatDSN()
}

func createTestDatabase(ctx context.Context, dsn, name string) error {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// A DSN can name a database containing a literal backtick.
	_, err = db.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS `"+strings.ReplaceAll(name, "`", "``")+"`")
	return err
}

func MySQLDB(t testing.TB) *sql.DB {
	t.Helper()
	db, err := sql.Open("mysql", MySQLDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}
