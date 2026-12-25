package appinstall

import (
	"context"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	cmsgSignerCertInfoParam = 7
	trustedPublisher        = "OpenAI OpCo, LLC"
)

var (
	crypt32          = windows.NewLazySystemDLL("crypt32.dll")
	cryptMsgGetParam = crypt32.NewProc("CryptMsgGetParam")
	cryptMsgClose    = crypt32.NewProc("CryptMsgClose")
)

// officialProgram checks a program of a release. OpenAI has signed them all but two
// in 0.180.0. For these it may do so at any time.
func officialProgram(_ context.Context, program, name string) error {
	who, err := publisher(program)
	switch {
	case err == nil && isOpenAI(who):
		return nil
	case name == "codex-path/rg.exe" && unsigned(err):
		return nil // Not signed at all. Only the sum of the archive speaks for it.
	case name == "codex-resources/voice/bin/vcruntime140.dll" && err == nil && slices.Contains(who.Organization, "Microsoft Corporation"):
		return nil
	}
	return fmt.Errorf("%w: %s: %v %v", errBroken, name, who, err)
}

// SignedByOpenAI verifies the Authenticode signature of a program, without asking
// the network whether the certificate was withdrawn.
func SignedByOpenAI(path string) bool {
	who, err := publisher(path)
	return err == nil && isOpenAI(who)
}

func unsigned(err error) bool {
	var code windows.Errno
	return errors.As(err, &code) && uint32(code) == uint32(windows.TRUST_E_NOSIGNATURE)
}

func isOpenAI(who pkix.Name) bool {
	return who.CommonName == trustedPublisher && slices.Contains(who.Organization, trustedPublisher)
}

var errNoPublisher = errors.New("cannot read who has signed this")

// publisher returns who has signed a program, if the signature is valid.
func publisher(path string) (who pkix.Name, err error) {
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return who, err
	}
	fileInfo := windows.WinTrustFileInfo{
		Size:     uint32(unsafe.Sizeof(windows.WinTrustFileInfo{})),
		FilePath: p16,
	}
	data := &windows.WinTrustData{
		Size:                            uint32(unsafe.Sizeof(windows.WinTrustData{})),
		UIChoice:                        windows.WTD_UI_NONE,
		RevocationChecks:                windows.WTD_REVOKE_NONE,
		UnionChoice:                     windows.WTD_CHOICE_FILE,
		FileOrCatalogOrBlobOrSgnrOrCert: unsafe.Pointer(&fileInfo),
		StateAction:                     windows.WTD_STATEACTION_VERIFY,
		ProvFlags:                       windows.WTD_REVOCATION_CHECK_NONE | windows.WTD_CACHE_ONLY_URL_RETRIEVAL,
	}
	verifyErr := windows.WinVerifyTrustEx(windows.InvalidHWND, &windows.WINTRUST_ACTION_GENERIC_VERIFY_V2, data)
	data.StateAction = windows.WTD_STATEACTION_CLOSE
	_ = windows.WinVerifyTrustEx(windows.InvalidHWND, &windows.WINTRUST_ACTION_GENERIC_VERIFY_V2, data)
	runtime.KeepAlive(&fileInfo)
	if verifyErr != nil {
		runtime.KeepAlive(p16)
		return who, verifyErr
	}
	var certStore, msg windows.Handle
	err = windows.CryptQueryObject(
		windows.CERT_QUERY_OBJECT_FILE,
		unsafe.Pointer(p16),
		windows.CERT_QUERY_CONTENT_FLAG_PKCS7_SIGNED_EMBED,
		windows.CERT_QUERY_FORMAT_FLAG_BINARY,
		0, nil, nil, nil, &certStore, &msg, nil,
	)
	runtime.KeepAlive(p16)
	if err != nil {
		return who, errNoPublisher
	}
	defer windows.CertCloseStore(certStore, 0)
	defer cryptMsgClose.Call(uintptr(msg))

	var size uint32
	r, _, _ := cryptMsgGetParam.Call(uintptr(msg), cmsgSignerCertInfoParam, 0, 0, uintptr(unsafe.Pointer(&size)))
	if r == 0 || size == 0 {
		return who, errNoPublisher
	}
	// Allocate aligned storage for CERT_INFO returned by CryptMsgGetParam.
	word := uint32(unsafe.Sizeof(uintptr(0)))
	buf := make([]uintptr, (size+word-1)/word)
	r, _, _ = cryptMsgGetParam.Call(uintptr(msg), cmsgSignerCertInfoParam, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	if r == 0 {
		return who, errNoPublisher
	}
	cert, err := windows.CertFindCertificateInStore(
		certStore,
		windows.X509_ASN_ENCODING|windows.PKCS_7_ASN_ENCODING,
		0,
		windows.CERT_FIND_SUBJECT_CERT,
		unsafe.Pointer(&buf[0]),
		nil,
	)
	runtime.KeepAlive(buf)
	if err != nil || cert == nil {
		return who, errNoPublisher
	}
	defer windows.CertFreeCertificateContext(cert)
	parsed, err := x509.ParseCertificate(unsafe.Slice(cert.EncodedCert, cert.Length))
	if err != nil {
		return who, errNoPublisher
	}
	return parsed.Subject, nil
}
