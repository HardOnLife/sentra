package db

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"sentra/internal/config"
	"sentra/internal/proxy"
	"sentra/internal/store"

	_ "modernc.org/sqlite"
)

// WebUIManager provisions and launches Sentra's local offline PHP Database Studio at https://db.<tld>:<port>.
type WebUIManager struct {
	cfg        *config.Config
	store      *store.Store
	supervisor *Supervisor
	certs      *proxy.CertManager
	hosts      *proxy.HostsManager
}

// NewWebUIManager constructs the local Web Database UI controller.
func NewWebUIManager(
	cfg *config.Config,
	st *store.Store,
	sup *Supervisor,
	certs *proxy.CertManager,
	hosts *proxy.HostsManager,
) *WebUIManager {
	return &WebUIManager{
		cfg:        cfg,
		store:      st,
		supervisor: sup,
		certs:      certs,
		hosts:      hosts,
	}
}

// Domain returns the local domain for the Web Database UI (e.g. db.test).
func (w *WebUIManager) Domain() string {
	return "db." + strings.Trim(w.cfg.TLD, ".")
}

// URL returns the full HTTPS URL for the Web Database UI.
func (w *WebUIManager) URL() string {
	if w.cfg.HTTPSPort == 443 {
		return fmt.Sprintf("https://%s/", w.Domain())
	}
	return fmt.Sprintf("https://%s:%d/", w.Domain(), w.cfg.HTTPSPort)
}

// Prepare writes the offline single-file PHP Database Studio, registers its virtual host,
// issues a local TLS certificate, and ensures /etc/hosts contains db.<tld>.
func (w *WebUIManager) Prepare() (string, error) {
	toolDir := filepath.Join(w.cfg.Paths.DataDir, "tools", "db-studio")
	if err := os.MkdirAll(toolDir, 0o755); err != nil {
		return "", fmt.Errorf("create db-studio directory: %w", err)
	}

	phpScript := buildOfflineDBStudioPHP(w.cfg.ProjectsDir, w.cfg.MariaDBPort)
	indexPath := filepath.Join(toolDir, "index.php")
	if err := os.WriteFile(indexPath, []byte(phpScript), 0o644); err != nil {
		return "", fmt.Errorf("write db-studio index.php: %w", err)
	}

	domain := w.Domain()
	if w.certs != nil {
		_, _ = w.certs.LoadOrIssueDomainCert(domain)
	}

	if err := w.registerVirtualHost(domain, toolDir); err != nil {
		return "", err
	}

	if w.hosts != nil && !w.hasHostEntry(domain) {
		projects, _ := w.store.ListProjects()
		_ = w.hosts.SyncProjects(projects)
	}

	return w.URL(), nil
}

func (w *WebUIManager) registerVirtualHost(domain, toolDir string) error {
	db, err := sql.Open("sqlite", w.cfg.Paths.DBPath)
	if err != nil {
		return fmt.Errorf("open state db for virtual host registration: %w", err)
	}
	defer db.Close()

	phpVer := "8.4"
	if runtimes, rtErr := w.store.ListRuntimes(); rtErr == nil {
		for _, rt := range runtimes {
			if rt.Installed && strings.HasPrefix(rt.Channel, "php-") {
				phpVer = strings.TrimPrefix(rt.Channel, "php-")
				break
			}
		}
	}

	_, execErr := db.Exec(`
		INSERT INTO projects (name, path, domain, template, php_version, https_enabled, is_running, db_mode)
		VALUES ('sentra-db', ?, ?, 'PHP App', ?, 1, 1, 'mariadb')
		ON CONFLICT(name) DO UPDATE SET
			path = excluded.path,
			domain = excluded.domain,
			php_version = excluded.php_version,
			https_enabled = 1,
			is_running = 1
	`, toolDir, domain, phpVer)
	if execErr != nil {
		return fmt.Errorf("register db-studio virtual host: %w", execErr)
	}
	return nil
}

func (w *WebUIManager) hasHostEntry(domain string) bool {
	data, err := os.ReadFile("/etc/hosts")
	if err != nil {
		return false
	}
	return strings.Contains(string(data), domain)
}

func buildOfflineDBStudioPHP(projectsDir string, mariaPort int) string {
	escapedDir := strings.ReplaceAll(projectsDir, `'`, `\'`)
	return fmt.Sprintf(`<?php
declare(strict_types=1);
session_start();

$projectsRoot = '%s';
$mariaHost = '127.0.0.1';
$mariaPort = %d;

function quoteIdent(string $name): string {
    $q = chr(96);
    return $q . str_replace($q, $q . $q, $name) . $q;
}

function discoverSqliteFiles(string $root): array {
    $files = [];
    if (!is_dir($root)) {
        return $files;
    }
    foreach (scandir($root) ?: [] as $proj) {
        if ($proj === '.' || $proj === '..') continue;
        $projPath = $root . DIRECTORY_SEPARATOR . $proj;
        if (!is_dir($projPath)) continue;
        foreach ([$projPath . '/database', $projPath] as $dir) {
            if (!is_dir($dir)) continue;
            foreach (scandir($dir) ?: [] as $entry) {
                $ext = strtolower(pathinfo($entry, PATHINFO_EXTENSION));
                if (in_array($ext, ['sqlite', 'sqlite3', 'db'], true)) {
                    $full = $dir . DIRECTORY_SEPARATOR . $entry;
                    if (is_file($full)) {
                        $files[$full] = $proj . ' / ' . $entry;
                    }
                }
            }
        }
    }
    return $files;
}

$sqliteFiles = discoverSqliteFiles($projectsRoot);
$engine = $_GET['engine'] ?? ($_POST['engine'] ?? 'mariadb');
$selectedDB = $_GET['db'] ?? ($_POST['db'] ?? '');
$selectedTable = $_GET['table'] ?? ($_POST['table'] ?? '');
$sqlQuery = $_POST['sql_query'] ?? '';
$statusError = '';
$statusNotice = '';
$databases = [];
$tables = [];
$columns = [];
$rows = [];
$queryResult = null;
$queryDurationMs = 0.0;

try {
    if ($engine === 'sqlite') {
        if ($selectedDB === '' && count($sqliteFiles) > 0) {
            $selectedDB = array_key_first($sqliteFiles);
        }
        if ($selectedDB !== '' && isset($sqliteFiles[$selectedDB])) {
            $pdo = new PDO('sqlite:' . $selectedDB, null, null, [
                PDO::ATTR_ERRMODE => PDO::ERRMODE_EXCEPTION,
                PDO::ATTR_DEFAULT_FETCH_MODE => PDO::FETCH_ASSOC,
            ]);
            $stmt = $pdo->query("SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%%' ORDER BY name ASC");
            $tables = $stmt ? $stmt->fetchAll(PDO::FETCH_COLUMN) : [];
        }
    } else {
        $engine = 'mariadb';
        $dsn = sprintf('mysql:host=%%s;port=%%d;charset=utf8mb4', $mariaHost, $mariaPort);
        $pdo = new PDO($dsn, 'root', '', [
            PDO::ATTR_ERRMODE => PDO::ERRMODE_EXCEPTION,
            PDO::ATTR_DEFAULT_FETCH_MODE => PDO::FETCH_ASSOC,
            PDO::ATTR_TIMEOUT => 3,
        ]);
        $sysSchemas = ['information_schema', 'performance_schema', 'mysql', 'sys'];
        $allDBs = $pdo->query('SHOW DATABASES')->fetchAll(PDO::FETCH_COLUMN);
        foreach ($allDBs as $dbItem) {
            if (!in_array(strtolower((string)$dbItem), $sysSchemas, true)) {
                $databases[] = (string)$dbItem;
            }
        }
        if ($selectedDB === '' && count($databases) > 0) {
            $selectedDB = $databases[0];
        }
        if ($selectedDB !== '' && in_array($selectedDB, $databases, true)) {
            $pdo->exec('USE ' . quoteIdent($selectedDB));
            $tables = $pdo->query('SHOW TABLES')->fetchAll(PDO::FETCH_COLUMN);
        }
    }

    if (isset($pdo) && $sqlQuery !== '') {
        $t0 = microtime(true);
        $stmt = $pdo->query($sqlQuery);
        $queryDurationMs = round((microtime(true) - $t0) * 1000, 2);
        if ($stmt && $stmt->columnCount() > 0) {
            $queryResult = $stmt->fetchAll();
            $statusNotice = sprintf('Returned %%d row(s) in %%.2f ms', count($queryResult), $queryDurationMs);
        } else {
            $affected = $stmt ? $stmt->rowCount() : 0;
            $statusNotice = sprintf('Statement executed (%%d row(s) affected) in %%.2f ms', $affected, $queryDurationMs);
        }
    }

    if (isset($pdo) && $selectedTable !== '' && in_array($selectedTable, $tables, true)) {
        if ($engine === 'sqlite') {
            $columns = $pdo->query('PRAGMA table_info(' . quoteIdent($selectedTable) . ')')->fetchAll();
        } else {
            $columns = $pdo->query('DESCRIBE ' . quoteIdent($selectedTable))->fetchAll();
        }
        $rows = $pdo->query('SELECT * FROM ' . quoteIdent($selectedTable) . ' LIMIT 100')->fetchAll();
    }
} catch (Throwable $e) {
    $statusError = $e->getMessage();
}
?>
<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Sentra Database Studio</title>
<style>
  :root {
    --bg: #1e1e1e; --surface: #282828; --surface-2: #323232; --border: #3d3d3d;
    --text: #f3f3f3; --muted: #a3a3a3; --accent: #3584e4; --ok: #2ec27e; --err: #e01b24;
  }
  * { box-sizing: border-box; }
  body { margin: 0; font-family: system-ui, -apple-system, sans-serif; background: var(--bg); color: var(--text); display: flex; height: 100vh; }
  aside { width: 270px; background: var(--surface); border-right: 1px solid var(--border); padding: 16px; display: flex; flex-direction: column; gap: 14px; overflow-y: auto; }
  main { flex: 1; padding: 20px; overflow-y: auto; display: flex; flex-direction: column; gap: 16px; }
  h1 { font-size: 15px; margin: 0; letter-spacing: 0.2px; }
  label { font-size: 11px; text-transform: uppercase; color: var(--muted); font-weight: 700; display: block; margin-bottom: 5px; }
  select, textarea, button { font: inherit; border-radius: 8px; border: 1px solid var(--border); background: var(--surface-2); color: var(--text); padding: 8px 10px; }
  select { width: 100%%; }
  textarea { width: 100%%; min-height: 92px; font-family: monospace; font-size: 13px; resize: vertical; }
  button.primary { background: var(--accent); border-color: var(--accent); color: #fff; font-weight: 600; cursor: pointer; }
  .nav-list { list-style: none; padding: 0; margin: 0; display: flex; flex-direction: column; gap: 4px; }
  .nav-list a { display: block; padding: 7px 10px; border-radius: 7px; color: var(--text); text-decoration: none; font-size: 13px; }
  .nav-list a:hover { background: var(--surface-2); }
  .nav-list a.active { background: var(--accent); color: #fff; font-weight: 600; }
  .card { background: var(--surface); border: 1px solid var(--border); border-radius: 12px; padding: 14px; }
  .banner { padding: 10px 14px; border-radius: 9px; font-size: 13px; }
  .banner.err { background: rgba(224, 27, 36, 0.18); border: 1px solid var(--err); color: #ff9c9c; }
  .banner.ok { background: rgba(46, 194, 126, 0.16); border: 1px solid var(--ok); color: #8ff0a4; }
  .table-wrap { overflow-x: auto; }
  table { width: 100%%; border-collapse: collapse; font-size: 12.5px; }
  th, td { text-align: left; padding: 8px 10px; border-bottom: 1px solid var(--border); white-space: nowrap; max-width: 320px; overflow: hidden; text-overflow: ellipsis; }
  th { color: var(--muted); font-weight: 600; background: var(--surface-2); }
  .pill { display: inline-block; padding: 2px 8px; border-radius: 99px; font-size: 11px; background: var(--surface-2); color: var(--muted); }
</style>
</head>
<body>
<aside>
  <div>
    <h1>Sentra Database Studio</h1>
    <span class="pill">Offline Local Inspector</span>
  </div>
  <form method="get">
    <label>Engine</label>
    <select name="engine" onchange="this.form.submit()">
      <option value="mariadb" <?= $engine === 'mariadb' ? 'selected' : '' ?>>MariaDB (127.0.0.1:<?= $mariaPort ?>)</option>
      <option value="sqlite" <?= $engine === 'sqlite' ? 'selected' : '' ?>>Project SQLite</option>
    </select>
  </form>

  <?php if ($engine === 'mariadb'): ?>
  <form method="get">
    <input type="hidden" name="engine" value="mariadb">
    <label>Schema</label>
    <select name="db" onchange="this.form.submit()">
      <?php if (count($databases) === 0): ?>
        <option value="">No user databases</option>
      <?php endif; ?>
      <?php foreach ($databases as $dbOpt): ?>
        <option value="<?= htmlspecialchars($dbOpt) ?>" <?= $selectedDB === $dbOpt ? 'selected' : '' ?>><?= htmlspecialchars($dbOpt) ?></option>
      <?php endforeach; ?>
    </select>
  </form>
  <?php else: ?>
  <form method="get">
    <input type="hidden" name="engine" value="sqlite">
    <label>SQLite File</label>
    <select name="db" onchange="this.form.submit()">
      <?php if (count($sqliteFiles) === 0): ?>
        <option value="">No .sqlite files found</option>
      <?php endif; ?>
      <?php foreach ($sqliteFiles as $pathKey => $label): ?>
        <option value="<?= htmlspecialchars($pathKey) ?>" <?= $selectedDB === $pathKey ? 'selected' : '' ?>><?= htmlspecialchars($label) ?></option>
      <?php endforeach; ?>
    </select>
  </form>
  <?php endif; ?>

  <div>
    <label>Tables (<?= count($tables) ?>)</label>
    <ul class="nav-list">
      <?php foreach ($tables as $tbl): ?>
        <li>
          <a class="<?= $selectedTable === $tbl ? 'active' : '' ?>"
             href="?engine=<?= urlencode($engine) ?>&db=<?= urlencode($selectedDB) ?>&table=<?= urlencode((string)$tbl) ?>">
            <?= htmlspecialchars((string)$tbl) ?>
          </a>
        </li>
      <?php endforeach; ?>
    </ul>
  </div>
</aside>

<main>
  <?php if ($statusError !== ''): ?>
    <div class="banner err"><strong>Connection / Query Error:</strong> <?= htmlspecialchars($statusError) ?></div>
  <?php endif; ?>
  <?php if ($statusNotice !== ''): ?>
    <div class="banner ok"><?= htmlspecialchars($statusNotice) ?></div>
  <?php endif; ?>

  <div class="card">
    <form method="post">
      <input type="hidden" name="engine" value="<?= htmlspecialchars($engine) ?>">
      <input type="hidden" name="db" value="<?= htmlspecialchars($selectedDB) ?>">
      <input type="hidden" name="table" value="<?= htmlspecialchars($selectedTable) ?>">
      <label>SQL Query Runner</label>
      <textarea name="sql_query" placeholder="SELECT * FROM users LIMIT 25;"><?= htmlspecialchars($sqlQuery) ?></textarea>
      <div style="margin-top: 8px; display: flex; justify-content: flex-end;">
        <button type="submit" class="primary">Run SQL</button>
      </div>
    </form>
  </div>

  <?php if (is_array($queryResult)): ?>
  <div class="card">
    <label>Query Output (<?= count($queryResult) ?> rows)</label>
    <div class="table-wrap">
      <?php if (count($queryResult) === 0): ?>
        <p style="color: var(--muted); font-size: 13px;">Query returned 0 rows.</p>
      <?php else: ?>
        <table>
          <thead><tr><?php foreach (array_keys($queryResult[0]) as $col): ?><th><?= htmlspecialchars((string)$col) ?></th><?php endforeach; ?></tr></thead>
          <tbody>
            <?php foreach ($queryResult as $r): ?>
              <tr><?php foreach ($r as $val): ?><td><?= htmlspecialchars($val === null ? 'NULL' : (string)$val) ?></td><?php endforeach; ?></tr>
            <?php endforeach; ?>
          </tbody>
        </table>
      <?php endif; ?>
    </div>
  </div>
  <?php endif; ?>

  <?php if ($selectedTable !== '' && in_array($selectedTable, $tables, true)): ?>
  <div class="card">
    <label>Table Structure: <?= htmlspecialchars($selectedTable) ?></label>
    <div class="table-wrap">
      <table>
        <thead><tr><?php if (count($columns) > 0) foreach (array_keys($columns[0]) as $c): ?><th><?= htmlspecialchars((string)$c) ?></th><?php endforeach; ?></tr></thead>
        <tbody>
          <?php foreach ($columns as $colRow): ?>
            <tr><?php foreach ($colRow as $v): ?><td><?= htmlspecialchars($v === null ? 'NULL' : (string)$v) ?></td><?php endforeach; ?></tr>
          <?php endforeach; ?>
        </tbody>
      </table>
    </div>
  </div>

  <div class="card">
    <label>Table Rows (Up to 100): <?= htmlspecialchars($selectedTable) ?></label>
    <div class="table-wrap">
      <?php if (count($rows) === 0): ?>
        <p style="color: var(--muted); font-size: 13px;">Table is empty.</p>
      <?php else: ?>
        <table>
          <thead><tr><?php foreach (array_keys($rows[0]) as $c): ?><th><?= htmlspecialchars((string)$c) ?></th><?php endforeach; ?></tr></thead>
          <tbody>
            <?php foreach ($rows as $dataRow): ?>
              <tr><?php foreach ($dataRow as $v): ?><td><?= htmlspecialchars($v === null ? 'NULL' : (string)$v) ?></td><?php endforeach; ?></tr>
            <?php endforeach; ?>
          </tbody>
        </table>
      <?php endif; ?>
    </div>
  </div>
  <?php endif; ?>
</main>
</body>
</html>
`, escapedDir, mariaPort)
}