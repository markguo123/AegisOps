package cmdplan

import (
	"fmt"
	"path"
	"strings"
	"unicode"
)

// PodExecProof 是数据库客户端 payload 的只读证明结论。
type PodExecProof int

const (
	// PodExecProofUnprovable 表示结构合法但无法证明只读，保持逐次审批。
	PodExecProofUnprovable PodExecProof = iota
	// PodExecProofReadOnly 表示已按语句语法证明为单条只读语句。
	PodExecProofReadOnly
	// PodExecProofDenied 表示明确包含写入、多语句或危险语法，硬拒。
	PodExecProofDenied
)

// PodExecReadOnlyProof 只按程序与 payload 语法判定只读性，不依赖模型输入元数据。
// 未覆盖的程序返回 Unprovable，由其继续落在审批层。
func PodExecReadOnlyProof(r PodExecRequest) (PodExecProof, string) {
	if len(r.Argv) == 0 {
		return PodExecProofUnprovable, ""
	}
	switch path.Base(r.Argv[0]) {
	case "mysql", "mariadb":
		return proveMySQL(r.Argv[1:])
	case "psql":
		return provePSQL(r.Argv[1:])
	case "redis-cli":
		return proveRedis(r.Argv[1:])
	}
	return PodExecProofUnprovable, ""
}

type sqlDialect int

const (
	sqlMySQL sqlDialect = iota
	sqlPostgres
)

var dangerousSQLWords = []string{
	"INSERT", "UPDATE", "DELETE", "REPLACE", "MERGE", "UPSERT",
	"CREATE", "ALTER", "DROP", "TRUNCATE", "RENAME",
	"GRANT", "REVOKE", "CALL", "DO", "HANDLER", "LOAD", "LOAD_FILE",
	"SET", "LOCK", "UNLOCK", "FLUSH", "RESET", "PURGE", "KILL",
	"SHUTDOWN", "INSTALL", "UNINSTALL", "PREPARE", "DEALLOCATE", "EXECUTE",
	"COPY", "VACUUM", "ANALYZE", "REFRESH", "COMMENT", "SECURITY",
	"ATTACH", "DETACH", "PRAGMA", "BEGIN", "COMMIT", "ROLLBACK",
	"SAVEPOINT", "RELEASE", "INTO",
}

var dangerousSQLPhrases = []string{
	" FOR UPDATE ",
	" FOR NO KEY UPDATE ",
	" FOR KEY SHARE ",
	" LOCK IN SHARE MODE ",
	" INTO OUTFILE ",
	" INTO DUMPFILE ",
}

func proveSQL(payload string, dialect sqlDialect) (PodExecProof, string) {
	words, err := readOnlySQLWords(payload)
	if err != nil {
		return PodExecProofDenied, err.Error()
	}
	if len(words) == 0 {
		return PodExecProofUnprovable, "SQL 语句为空"
	}
	switch words[0] {
	case "SHOW", "DESCRIBE", "DESC":
		// SHOW CREATE TABLE 等语句只读取元数据，不含写入能力。
		return PodExecProofReadOnly, ""
	case "SELECT", "EXPLAIN", "WITH":
	default:
		return PodExecProofDenied, "只允许 SELECT/SHOW/DESCRIBE/EXPLAIN/WITH 开头的单条只读语句"
	}
	if words[0] == "EXPLAIN" && containsWord(words, "ANALYZE") {
		return PodExecProofDenied, "EXPLAIN ANALYZE 会真实执行语句"
	}
	if words[0] == "WITH" && !containsWord(words, "SELECT") {
		return PodExecProofDenied, "WITH 语句必须包含 SELECT"
	}
	for _, word := range dangerousSQLWords {
		if containsWord(words, word) {
			return PodExecProofDenied, "包含写入、会话变更或输出文件关键字：" + word
		}
	}
	joined := " " + strings.Join(words, " ") + " "
	for _, phrase := range dangerousSQLPhrases {
		if strings.Contains(joined, phrase) {
			return PodExecProofDenied, "包含只读边界外的语法：" + strings.TrimSpace(phrase)
		}
	}
	if strings.HasPrefix(strings.TrimSpace(payload), "\\") {
		return PodExecProofDenied, "不允许执行客户端元命令"
	}
	if dialect == sqlPostgres && (strings.Contains(strings.ToLower(payload), "\\copy") ||
		strings.Contains(strings.ToLower(payload), "\\i ") ||
		strings.Contains(strings.ToLower(payload), "\\o ")) {
		return PodExecProofDenied, "不允许执行 psql 元命令"
	}
	return PodExecProofReadOnly, ""
}

// readOnlySQLWords 提取引号外的关键字，并在遇到注释、多语句时直接拒绝。
func readOnlySQLWords(payload string) ([]string, error) {
	trimmed := strings.TrimSpace(payload)
	for _, suffix := range []string{"\\G", "\\g"} {
		trimmed = strings.TrimSpace(strings.TrimSuffix(trimmed, suffix))
	}
	if trimmed == "" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "\\") {
		return nil, fmt.Errorf("不允许执行客户端元命令")
	}
	runes := []rune(trimmed)
	var words []string
	var token strings.Builder
	flush := func() {
		if token.Len() > 0 {
			words = append(words, strings.ToUpper(token.String()))
			token.Reset()
		}
	}
	var quote rune
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		if quote != 0 {
			switch {
			case c == '\\' && quote == '\'':
				i++ // 保守跳过转义字符，兼容 MySQL/psql 字符串
			case c == quote:
				if i+1 < len(runes) && runes[i+1] == quote {
					i++ // 连写引号是转义
					continue
				}
				quote = 0
			}
			continue
		}
		switch {
		case c == '\'' || c == '"' || c == '`':
			flush()
			quote = c
		case c == '-' && i+1 < len(runes) && runes[i+1] == '-':
			return nil, fmt.Errorf("不允许 SQL 注释")
		case c == '#':
			return nil, fmt.Errorf("不允许 SQL 注释")
		case c == '/' && i+1 < len(runes) && runes[i+1] == '*':
			return nil, fmt.Errorf("不允许 SQL 注释")
		case c == ';':
			rest := strings.TrimSpace(string(runes[i+1:]))
			for _, suffix := range []string{"\\G", "\\g"} {
				rest = strings.TrimSpace(strings.TrimSuffix(rest, suffix))
			}
			if rest != "" {
				return nil, fmt.Errorf("只允许单条语句")
			}
			i = len(runes)
		case unicode.IsLetter(c) || unicode.IsDigit(c) || c == '_':
			token.WriteRune(c)
		default:
			flush()
		}
	}
	flush()
	return words, nil
}

func containsWord(words []string, want string) bool {
	for _, word := range words {
		if word == want {
			return true
		}
	}
	return false
}

func proveMySQL(args []string) (PodExecProof, string) {
	safe := map[string]bool{
		"-B": true, "--batch": true, "-E": true, "--vertical": true,
		"-N": true, "--skip-column-names": true, "-s": true, "--silent": true,
		"-r": true, "--raw": true, "-q": true, "--quick": true,
		"-A": true, "--no-auto-rehash": true, "--column-type-info": true,
	}
	withValue := map[string]bool{
		"-h": true, "--host": true, "-P": true, "--port": true,
		"-u": true, "--user": true, "-D": true, "--database": true,
		"--protocol": true, "--connect-timeout": true,
		"--defaults-file": true, "--defaults-extra-file": true,
		"-S": true, "--socket": true,
	}
	var payload []string
	executes := 0
	for i := 0; i < len(args); i++ {
		arg := args[i]
		name, value, hasValue := strings.Cut(arg, "=")
		switch {
		case arg == "-e" || arg == "--execute" || name == "--execute" && hasValue:
			executes++
			if executes > 1 {
				return PodExecProofDenied, "多次 --execute 会执行多条语句"
			}
			if hasValue {
				payload = append(payload, value)
				continue
			}
			if i+1 >= len(args) {
				return PodExecProofUnprovable, "--execute 缺少语句"
			}
			i++
			payload = append(payload, args[i])
		case safe[arg]:
		case withValue[arg]:
			if i+1 >= len(args) {
				return PodExecProofUnprovable, arg + " 缺少参数值"
			}
			i++
		case strings.HasPrefix(arg, "-p") || arg == "--password" || strings.HasPrefix(arg, "--password="):
			return PodExecProofDenied, "密码不得出现在 argv，请使用容器内凭据文件或默认配置文件"
		case arg == "--init-command" || strings.HasPrefix(arg, "--init-command=") ||
			arg == "--system-command" || strings.HasPrefix(arg, "--system-command="):
			return PodExecProofDenied, arg + " 会执行额外语句"
		case strings.HasPrefix(arg, "-"):
			return PodExecProofUnprovable, "未识别的 mysql 参数 " + arg
		default:
			return PodExecProofUnprovable, "mysql 位置参数无法证明只读"
		}
	}
	if executes == 0 {
		return PodExecProofUnprovable, "未使用 --execute，mysql 会从 stdin 读取语句"
	}
	return proveSQL(strings.Join(payload, " "), sqlMySQL)
}

func provePSQL(args []string) (PodExecProof, string) {
	safe := map[string]bool{
		"-X": true, "--no-psqlrc": true, "-A": true, "--no-align": true,
		"-t": true, "--tuples-only": true, "-q": true, "--quiet": true,
		"-w": true, "--no-password": true, "-l": true, "--list": true,
	}
	withValue := map[string]bool{
		"-h": true, "--host": true, "-p": true, "--port": true,
		"-U": true, "--username": true, "-F": true, "--field-separator": true,
		"-R": true, "--record-separator": true, "-P": true, "--pset": true,
		"-v": true, "--set": true,
	}
	var payload []string
	commands := 0
	for i := 0; i < len(args); i++ {
		arg := args[i]
		name, value, hasValue := strings.Cut(arg, "=")
		switch {
		case arg == "-c" || arg == "--command" || name == "--command" && hasValue:
			commands++
			if commands > 1 {
				return PodExecProofDenied, "多次 -c 会执行多条语句"
			}
			if hasValue {
				payload = append(payload, value)
				continue
			}
			if i+1 >= len(args) {
				return PodExecProofUnprovable, "-c 缺少语句"
			}
			i++
			payload = append(payload, args[i])
		case arg == "-d" || arg == "--dbname" || name == "--dbname" && hasValue:
			conninfo := value
			if !hasValue {
				if i+1 >= len(args) {
					return PodExecProofUnprovable, arg + " 缺少参数值"
				}
				i++
				conninfo = args[i]
			}
			if strings.Contains(conninfo, "://") || strings.Contains(strings.ToLower(conninfo), "password=") {
				return PodExecProofDenied, "连接串中不得包含凭据"
			}
		case arg == "-f" || arg == "--file" || arg == "-W" || arg == "--password" ||
			arg == "-o" || arg == "--output" || arg == "-L" || arg == "--log-file":
			return PodExecProofDenied, arg + " 会执行脚本、提示密码或写入文件"
		case safe[arg]:
		case withValue[arg]:
			if i+1 >= len(args) {
				return PodExecProofUnprovable, arg + " 缺少参数值"
			}
			i++
		case strings.HasPrefix(arg, "-"):
			return PodExecProofUnprovable, "未识别的 psql 参数 " + arg
		default:
			return PodExecProofUnprovable, "psql 位置参数无法证明只读"
		}
	}
	if commands == 0 {
		return PodExecProofUnprovable, "未使用 -c，psql 会从 stdin 读取语句"
	}
	return proveSQL(strings.Join(payload, " "), sqlPostgres)
}

var redisReadCommands = map[string]bool{
	"GET": true, "MGET": true, "STRLEN": true, "GETRANGE": true,
	"EXISTS": true, "TYPE": true, "TTL": true, "PTTL": true,
	"SCAN": true, "DBSIZE": true, "INFO": true, "LASTSAVE": true,
	"RANDOMKEY": true, "DUMP": true, "HGET": true, "HGETALL": true,
	"HMGET": true, "HLEN": true, "HKEYS": true, "HVALS": true,
	"LLEN": true, "LRANGE": true, "LINDEX": true,
	"SMEMBERS": true, "SCARD": true, "SISMEMBER": true,
	"ZCARD": true, "ZRANGE": true, "ZRANGEBYSCORE": true, "ZSCORE": true,
	"XRANGE": true, "XLEN": true,
}

var redisDeniedCommands = map[string]bool{
	"SET": true, "SETEX": true, "SETNX": true, "GETSET": true, "MSET": true, "MSETNX": true,
	"DEL": true, "UNLINK": true, "EXPIRE": true, "PERSIST": true, "RENAME": true,
	"MOVE": true, "COPY": true, "RESTORE": true, "MIGRATE": true,
	"FLUSHALL": true, "FLUSHDB": true, "EVAL": true, "EVALSHA": true,
	"SCRIPT": true, "FUNCTION": true, "ACL": true, "CONFIG": true,
	"SHUTDOWN": true, "DEBUG": true, "MONITOR": true,
	"SUBSCRIBE": true, "PSUBSCRIBE": true, "PUBLISH": true, "SPUBLISH": true,
	"LPUSH": true, "RPUSH": true, "LPOP": true, "RPOP": true, "LINSERT": true,
	"SADD": true, "SREM": true, "SPOP": true,
	"HSET": true, "HDEL": true,
	"ZADD": true, "ZREM": true, "INCR": true, "DECR": true,
	"CLUSTER": true, "REPLICAOF": true, "SLAVEOF": true, "FAILOVER": true,
	"KEYS": true, "CLIENT": true, "MEMORY": true, "SLOWLOG": true, "OBJECT": true,
}

func proveRedis(args []string) (PodExecProof, string) {
	withValue := map[string]bool{
		"-h": true, "--host": true, "-p": true, "--port": true, "-n": true,
		"-s": true, "--socket": true, "--pattern": true, "--count": true, "--type": true,
	}
	safe := map[string]bool{
		"-c": true, "-3": true, "--tls": true, "--insecure": true,
		"--raw": true, "--no-raw": true, "--scan": true, "--no-auth-warning": true,
	}
	scanMode := false
	var tokens []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-a" || arg == "--pass" || arg == "--user" ||
			strings.HasPrefix(arg, "-a") && len(arg) > 2 ||
			strings.HasPrefix(arg, "--pass=") || strings.HasPrefix(arg, "--user="):
			return PodExecProofDenied, "密码或用户凭据不得出现在 argv"
		case arg == "--eval" || arg == "--ldb" || arg == "--rdb" || arg == "--pipe" || arg == "-x":
			return PodExecProofDenied, arg + " 会执行脚本、加载调试器或写入文件"
		case safe[arg]:
			if arg == "--scan" {
				scanMode = true
			}
		case withValue[arg]:
			if i+1 >= len(args) {
				return PodExecProofUnprovable, arg + " 缺少参数值"
			}
			i++
		case strings.HasPrefix(arg, "-"):
			return PodExecProofUnprovable, "未识别的 redis-cli 参数 " + arg
		default:
			tokens = append(tokens, strings.ToUpper(arg))
		}
	}
	if len(tokens) == 0 {
		if scanMode {
			return PodExecProofReadOnly, ""
		}
		return PodExecProofUnprovable, "未提供 redis 命令"
	}
	command := tokens[0]
	if redisDeniedCommands[command] {
		return PodExecProofDenied, "redis 命令 " + command + " 属于写入、管理或阻塞类操作"
	}
	if redisReadCommands[command] {
		return PodExecProofReadOnly, ""
	}
	return PodExecProofUnprovable, "redis 命令 " + command + " 不在只读证明集合内"
}
