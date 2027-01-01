// 备份包落盘加密。
//
// 为什么要有这一层：备份包里装着网站源码、证书私钥、数据库账号密码，是全盘最敏感的东西。
// 以前这些包就是明文 tar.gz，只要备份目录被人拿到（对象存储密钥泄露、异地副本落到别人机器、
// 运维把包发给别人排查），等于把整站连钥匙一起递出去。这里把它变成"面板自己有把钥匙，
// 包在盘上就是密文；要恢复、要下载、要导出，面板自动解开给你"。
//
// 几个定死的口径：
//  1. 钥匙单独一个文件 DataDir/backups.key（0600），**不进 store.json**。
//     store.json 会被打进备份包，钥匙要是在里面，加密就白做了。
//  2. 老包（明文）照旧能恢复：读的时候嗅开头 8 个字节，不是我们的魔数就当明文放过。
//     不搞一次性全量转格式那套，转一半断电就是全废。
//  3. 换机器/重装靠「迁移码」把钥匙带过去。迁移码是 base32 的钥匙本体，不是口令，
//     拿到就等于拿到钥匙，所以面板上要看它必须先输一遍当前密码。
//  4. 包头上带钥匙指纹：钥匙不对时当场说"钥匙不匹配"，而不是解到一半报"包坏了"。
package panel

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	// backupEncMagic 是密文包的开头。明文包开头是 gzip 的 1f 8b，绝不会撞上。
	backupEncMagic = "SANYIBK1"
	// backupEncChunk 单块明文大小。1MB 一块：内存稳，GCM 的块开销可以忽略。
	backupEncChunk = 1 << 20
	backupKeyBytes = 32
)

// backupKeyPath 钥匙文件位置：跟数据放一起，但不在 backups 目录里，
// 免得有人把整个 backups 目录拷走时连钥匙一起拷走。
func backupKeyPath() string { return filepath.Join(DataDir, "backups.key") }

// backupKeyRead 读钥匙。没钥匙返回 os.ErrNotExist（调用方据此判断"这台机器还没生成过"）。
func backupKeyRead() ([]byte, error) {
	b, err := os.ReadFile(backupKeyPath()) // #nosec G304 -- 固定路径：数据目录下的 backups.key
	if err != nil {
		return nil, err
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(key) != backupKeyBytes {
		return nil, fmt.Errorf("钥匙文件坏了（%s）：内容是空的或者不是 32 字节，别删别改，找技术支持", backupKeyPath())
	}
	return key, nil
}

// backupKeyEnsure 拿钥匙，没有就当场生一把。
// 用 O_EXCL 建文件：两个请求同时第一次跑备份时，只有一个能建成，另一个读到对方那把，
// 不会出现"两把钥匙、各自加密一半包"的灾难。
func backupKeyEnsure() ([]byte, error) {
	if key, err := backupKeyRead(); err == nil {
		return key, nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	key := make([]byte, backupKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("生不出钥匙（系统随机源不可用）：%w", err)
	}
	if err := os.MkdirAll(DataDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(backupKeyPath(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			// 抢输了，别人刚建好，读他的
			return backupKeyRead()
		}
		return nil, fmt.Errorf("钥匙存不下来（%s）：%w", backupKeyPath(), err)
	}
	if _, err := f.WriteString(base64.StdEncoding.EncodeToString(key) + "\n"); err != nil {
		f.Close()
		_ = os.Remove(backupKeyPath())
		return nil, fmt.Errorf("钥匙写不进去：%w", err)
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	_ = os.Chmod(backupKeyPath(), 0o600)
	return key, nil
}

// backupKeyFingerprint 钥匙指纹，8 字节十六进制。
// 放在包头上，用来一眼判断"这把钥匙对不对"，不用真解密。
func backupKeyFingerprint(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:8])
}

// backupKeyShort 给界面看的一小段指纹（前 8 位），够区分两把钥匙了。
func backupKeyShort(fp string) string {
	if len(fp) <= 8 {
		return fp
	}
	return fp[:8]
}

// backupKeyFingerprintBytes 包头里存的那 8 字节
func backupKeyFingerprintBytes(key []byte) []byte {
	sum := sha256.Sum256(key)
	return sum[:8]
}

// ---------- 迁移码 ----------

// migrationCode 把钥匙编成能打印、能抄、能发微信的一串字符。
// 形如 SYBK1-K7QM-3XPD-...，52 个有效字符（32 字节 base32），中间用短横线分块方便人对。
//
// 说清楚它是什么：这串字符**就是钥匙本身**，不是口令、不是哈希。
// 谁拿到它，谁就能解开你所有备份包。所以界面上看它要再输一遍密码。
func migrationCode(key []byte) string {
	enc := base32.StdEncoding.WithPadding(base32.NoPadding)
	raw := strings.ToUpper(enc.EncodeToString(key))
	var b strings.Builder
	b.WriteString("SYBK1-")
	for i, r := range raw {
		if i > 0 && i%4 == 0 {
			b.WriteByte('-')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// parseMigrationCode 反向还原。错在哪要说清楚：长度不对、字符不对、校验不过，
// 三种错给人的处理办法不一样，不能都笼统说"格式不对"。
func parseMigrationCode(code string) ([]byte, error) {
	clean := strings.ToUpper(strings.TrimSpace(code))
	clean = strings.NewReplacer("-", "", " ", "", "\n", "", "\r", "", "\t", "", "—", "", "－", "").Replace(clean)
	clean = strings.TrimPrefix(clean, "SYBK1")
	if clean == "" {
		return nil, errors.New("这串迁移码是空的")
	}
	enc := base32.StdEncoding.WithPadding(base32.NoPadding)
	key, err := enc.DecodeString(clean)
	if err != nil {
		return nil, errors.New("迁移码里有不认识的字符（只认 0-9 和 A-Z，除了 0、1、8、9 以外的数字也不会有），对着原文再抄一遍")
	}
	if len(key) != backupKeyBytes {
		return nil, fmt.Errorf("迁移码长度不对：解出来 %d 字节，应该是 %d 字节，八成是少抄或多抄了一段", len(key), backupKeyBytes)
	}
	return key, nil
}

// ---------- 加密写 ----------

// backupEncWriter 把明文流加密后写进 w。Close 时补一个"结束块"，读的一头才知道到哪儿停。
type backupEncWriter struct {
	w     io.Writer
	aead  cipher.AEAD
	nonce []byte // 12 字节：前 4 字节随机前缀 + 后 8 字节块序号
	seq   uint64
	buf   []byte
	// 攒满一块再加密：小文件（几百字节的清单）也只会产生一块，不会一个字节一个 GCM 块
}

func newBackupEncWriter(w io.Writer, key []byte) (*backupEncWriter, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	prefix := make([]byte, 4)
	if _, err := rand.Read(prefix); err != nil {
		return nil, err
	}
	// 包头：魔数 + 钥匙指纹 + 4 字节随机前缀
	hdr := make([]byte, 0, 20)
	hdr = append(hdr, []byte(backupEncMagic)...)
	hdr = append(hdr, backupKeyFingerprintBytes(key)...)
	hdr = append(hdr, prefix...)
	if _, err := w.Write(hdr); err != nil {
		return nil, err
	}
	nonce := make([]byte, 12)
	copy(nonce[:4], prefix)
	return &backupEncWriter{w: w, aead: aead, nonce: nonce, buf: make([]byte, 0, backupEncChunk)}, nil
}

func (e *backupEncWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		space := backupEncChunk - len(e.buf)
		take := len(p)
		if take > space {
			take = space
		}
		e.buf = append(e.buf, p[:take]...)
		p = p[take:]
		written += take
		if len(e.buf) == backupEncChunk {
			if err := e.flushChunk(); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

func (e *backupEncWriter) flushChunk() error {
	binary.BigEndian.PutUint64(e.nonce[4:], e.seq)
	e.seq++
	ct := e.aead.Seal(nil, e.nonce, e.buf, nil)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(ct)))
	if _, err := e.w.Write(lenBuf[:]); err != nil {
		return err
	}
	if _, err := e.w.Write(ct); err != nil {
		return err
	}
	e.buf = e.buf[:0]
	return nil
}

// Close 收尾：有剩下的明文就先打一块，最后写一个长度 0 的结束标记。
func (e *backupEncWriter) Close() error {
	if len(e.buf) > 0 {
		if err := e.flushChunk(); err != nil {
			return err
		}
	}
	var end [4]byte
	_, err := e.w.Write(end[:])
	return err
}

// ---------- 解密读 ----------

// backupEncReader 按块解密。一次只留一块明文在内存里。
type backupEncReader struct {
	r     io.Reader
	aead  cipher.AEAD
	nonce []byte
	seq   uint64
	plain []byte
	done  bool
}

func newBackupEncReader(r io.Reader, key []byte) (*backupEncReader, error) {
	hdr := make([]byte, 20)
	if _, err := io.ReadFull(r, hdr); err != nil {
		return nil, fmt.Errorf("备份包开头读不全，这个文件可能传坏了")
	}
	if string(hdr[:8]) != backupEncMagic {
		return nil, fmt.Errorf("这不是本面板的加密备份包")
	}
	if key == nil {
		return nil, errNoBackupKey
	}
	if want := backupKeyFingerprintBytes(key); string(hdr[8:16]) != string(want) {
		return nil, fmt.Errorf("%s（包上的指纹 %s，这台机器的钥匙是 %s）",
			errKeyMismatchText, hex.EncodeToString(hdr[8:16]), backupKeyFingerprint(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, 12)
	copy(nonce[:4], hdr[16:20])
	return &backupEncReader{r: r, aead: aead, nonce: nonce}, nil
}

var (
	errNoBackupKey = errors.New("这个备份包是加密的，但这台机器上没有钥匙（backups.key 不在了）。" +
		"把原来那台机器的迁移码导进来再恢复：设置 → 备份加密 → 导入迁移码")
	errKeyMismatchText = "这把钥匙打不开这个包。" +
		"这包是老机器/别的机器做的，把那台机器的迁移码导进来就能开：设置 → 备份加密 → 导入迁移码"
)

func (d *backupEncReader) Read(p []byte) (int, error) {
	for len(d.plain) == 0 {
		if d.done {
			return 0, io.EOF
		}
		var lenBuf [4]byte
		if _, err := io.ReadFull(d.r, lenBuf[:]); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return 0, fmt.Errorf("备份包在中间断了（没读到结束标记），文件不完整")
			}
			return 0, err
		}
		n := binary.BigEndian.Uint32(lenBuf[:])
		if n == 0 {
			d.done = true
			return 0, io.EOF
		}
		if n > backupEncChunk+64 { // 一块最大不超过 1MB + GCM 的 16 字节 tag，超了就是文件坏了
			return 0, fmt.Errorf("备份包里有一块长度不对（%d 字节），文件坏了", n)
		}
		ct := make([]byte, n)
		if _, err := io.ReadFull(d.r, ct); err != nil {
			return 0, fmt.Errorf("备份包在中间断了（有一块没读全），文件不完整")
		}
		binary.BigEndian.PutUint64(d.nonce[4:], d.seq)
		d.seq++
		pt, err := d.aead.Open(nil, d.nonce, ct, nil)
		if err != nil {
			return 0, fmt.Errorf("备份包解不开（第 %d 块校验不过）：文件被改过，或者钥匙不对", d.seq)
		}
		d.plain = pt
	}
	n := copy(p, d.plain)
	d.plain = d.plain[n:]
	return n, nil
}

// ---------- 对上层的一层薄膜 ----------

// backupFileEncrypted 嗅一下这个文件是不是我们加密过的包。
// 只读 8 个字节，几微秒，列表页逐条判断也不卡。
func backupFileEncrypted(path string) bool {
	f, err := os.Open(path) // #nosec G304 -- 本面板自己的备份目录
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [8]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false
	}
	return string(magic[:]) == backupEncMagic
}

// openBackupPlain 打开一个备份包，拿到的永远是**明文 tar.gz**（已经解好密）。
// 明文老包原样返回。上层（解包、下载、导出）都不用自己判断加没加密。
//
// 注意：这里读不出来会返回人话错误（没钥匙 / 钥匙不对 / 包坏了），
// 调用方直接把 err.Error() 给用户看，别再包一层"操作失败"。
func openBackupPlain(path string) (io.ReadCloser, error) {
	f, err := os.Open(path) // #nosec G304 -- 本面板自己的备份目录
	if err != nil {
		return nil, err
	}
	var magic [8]byte
	n, _ := io.ReadFull(f, magic[:])
	if n < 8 || string(magic[:]) != backupEncMagic {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			f.Close()
			return nil, err
		}
		return f, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, err
	}
	key, kerr := backupKeyRead()
	if kerr != nil {
		f.Close()
		if os.IsNotExist(kerr) {
			return nil, errNoBackupKey
		}
		return nil, kerr
	}
	dr, derr := newBackupEncReader(f, key)
	if derr != nil {
		f.Close()
		return nil, derr
	}
	return &plainReadCloser{Reader: dr, closer: f}, nil
}

type plainReadCloser struct {
	io.Reader
	closer io.Closer
}

func (p *plainReadCloser) Close() error { return p.closer.Close() }

// backupEncryptEnabled 现在做的备份要不要加密。
// 口径：钥匙存在就加密（装了就有）；有人显式在设置里关了就不加密（内部测试、或者他要给别人明文包）。
// 注意"没有钥匙"不等于"不加密"——做备份时会先备份KeyEnsure 生一把。
func backupEncryptEnabled() bool {
	if db != nil && db.getSetting("backup_encrypt") == "0" {
		return false
	}
	return true
}
