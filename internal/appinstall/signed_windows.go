package appinstall

import (
	"context"
	"crypto/x509"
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

func signedByOpenAI(_ context.Context, program string) error {
	if !SignedByOpenAI(program) {
		return fmt.Errorf("%w: %s", errBroken, program)
	}
	return nil
}

// SignedByOpenAI verifies the Authenticode signature of a program, without asking
// the network whether the certificate was withdrawn.
func SignedByOpenAI(path string) bool {
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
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
		return false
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
		return false
	}
	defer windows.CertCloseStore(certStore, 0)
	defer cryptMsgClose.Call(uintptr(msg))

	var size uint32
	r, _, _ := cryptMsgGetParam.Call(uintptr(msg), cmsgSignerCertInfoParam, 0, 0, uintptr(unsafe.Pointer(&size)))
	if r == 0 || size == 0 {
		return false
	}
	// Allocate aligned storage for CERT_INFO returned by CryptMsgGetParam.
	word := uint32(unsafe.Sizeof(uintptr(0)))
	buf := make([]uintptr, (size+word-1)/word)
	r, _, _ = cryptMsgGetParam.Call(uintptr(msg), cmsgSignerCertInfoParam, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	if r == 0 {
		return false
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
		return false
	}
	defer windows.CertFreeCertificateContext(cert)
	parsed, err := x509.ParseCertificate(unsafe.Slice(cert.EncodedCert, cert.Length))
	if err != nil {
		return false
	}
	return parsed.Subject.CommonName == trustedPublisher && slices.Contains(parsed.Subject.Organization, trustedPublisher)
}
