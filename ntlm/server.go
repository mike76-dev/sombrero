// Taken from https://github.com/hirochachacha/go-smb2
package ntlm

import (
	"bytes"
	"crypto/hmac"
	"crypto/md5"

	"crypto/rc4"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mike76-dev/sombrero/spnego"
	"github.com/mike76-dev/sombrero/stores"
	"github.com/mike76-dev/sombrero/utils"
	"lukechampine.com/frand"
)

// fits reports whether a field of the given length starting at off lies wholly inside a message
// of the given size. The sum is worked out in sixty-four bits: an offset and a length are read
// off the wire in thirty-two and sixteen, and added in the width they arrived in a large offset
// wraps round to a small one and the check waves it through.
func fits(off, length, size uint64) bool {
	return off+length <= size
}

// Server is an NTLMv2 authentication server.
type Server struct {
	targetName   string
	targetDomain string

	nmsg    []byte
	cmsg    []byte
	amsg    []byte
	session *Session

	mechTypes []asn1.ObjectIdentifier
	accounts  AccountStore

	// anonymous is whether a client that presents no credentials at all is
	// admitted, which is the server-wide setting the shares' own hang off.
	anonymous bool
}

// AccountStore defines the minimal account store.
type AccountStore interface {
	FindAccount(username, workgroup string) (stores.Account, error)
	FindWorkgroupByName(name string) (stores.Workgroup, error)
}

// ErrNoCredential is the failure of a login that presented nothing to check: an anonymous or
// guest login on a server admitting neither. It is no password guess, and is not counted as one.
var ErrNoCredential = errors.New("no credential presented")

// ErrSuspended is the failure of a login to a workgroup whose renter is suspended; the
// credential is not checked, so it is no password guess either.
var ErrSuspended = errors.New("the subscription is suspended")

// suspender is what a store that knows the renters offers, to refuse the suspended ones' members.
type suspender interface {
	WorkgroupSuspended(workgroup string) (bool, error)
}

// resolveWorkgroup turns the domain a client sent into the UUID of the workgroup it refers to.
// The domain is either that UUID already or the name of a named workgroup. A UUID is returned in
// its canonical form whatever spelling it arrived in: uuid.Parse takes several, while the keys
// the share connections are held under are canonical, so the raw string cannot be passed on.
func (s *Server) resolveWorkgroup(domain string) (string, error) {
	if domain == "" {
		return "", nil
	}
	if u, err := uuid.Parse(domain); err == nil {
		// The anonymous identity is the server's own. A client that names it
		// would be logging in as an account with no password, which is not
		// what anonymous access is: that is the empty credential below.
		if u == stores.AnonymousWorkgroup {
			return "", errors.New("login failure")
		}
		return u.String(), nil
	}
	wg, err := s.accounts.FindWorkgroupByName(domain)
	if err != nil {
		return "", err
	}

	// A workgroup that is not there comes back as a zero Workgroup rather than an error, and the
	// zero Workgroup carries the zero UUID, which is a perfectly well-formed UUID that the
	// account lookup would go on to search under.
	if wg.ID == 0 {
		return "", errors.New("login failure")
	}
	return wg.UUID.String(), nil
}

// NewServer returns an initialized NTLMv2 server.
func NewServer(targetName, targetDomain string, store AccountStore, anonymous bool) *Server {
	mechTypes := make([]asn1.ObjectIdentifier, 1)
	mechTypes[0] = spnego.NlmpOid
	return &Server{
		targetName:   targetName,
		targetDomain: targetDomain,
		mechTypes:    mechTypes,
		accounts:     store,
		anonymous:    anonymous,
	}
}

// Negotiate generates an NTLM NEGOTIATE message to be put in SMB2_NEGOTIATE response.
func (s *Server) Negotiate() ([]byte, error) {
	return spnego.EncodeNegTokenInit2(s.mechTypes)
}

// Challenge generates an NTLM CHALLENGE message to be put in SMB2_SESSION_SETUP response Part 1.
func (s *Server) Challenge(nmsg []byte) (cmsg []byte, err error) {
	//        NegotiateMessage
	//   0-8: Signature
	//  8-12: MessageType
	// 12-16: NegotiateFlags
	// 16-24: DomainNameFields
	// 24-32: WorkstationFields
	// 32-40: Version
	//   40-: Payload

	s.nmsg = nmsg

	if len(nmsg) < 32 {
		return nil, errors.New("message length is too short")
	}

	if !bytes.Equal(nmsg[:8], signature) {
		return nil, errors.New("invalid signature")
	}

	if binary.LittleEndian.Uint32(nmsg[8:12]) != NtLmNegotiate {
		return nil, errors.New("invalid message type")
	}

	flags := binary.LittleEndian.Uint32(nmsg[12:16]) & defaultFlags
	flags |= NTLMSSP_NEGOTIATE_TARGET_INFO
	flags |= NTLMSSP_TARGET_TYPE_SERVER

	//        ChallengeMessage
	//   0-8: Signature
	//  8-12: MessageType
	// 12-20: TargetNameFields
	// 20-24: NegotiateFlags
	// 24-32: ServerChallenge
	// 32-40: _
	// 40-48: TargetInfoFields
	// 48-56: Version
	//   56-: Payload

	off := 48

	if flags&NTLMSSP_NEGOTIATE_VERSION != 0 {
		off += 8
	}

	targetName := utils.EncodeStringToBytes(s.targetName)
	targetDomain := utils.EncodeStringToBytes(s.targetDomain)
	targetNameLow := utils.EncodeStringToBytes(strings.ToLower(s.targetName))

	length := len(targetName)
	if flags&NTLMSSP_NEGOTIATE_TARGET_INFO != 0 {
		length += len(targetName) + 4    // MsvAvNbComputerName
		length += len(targetName) + 4    // MsvAvNbDomainName
		length += len(targetNameLow) + 4 // MsvAvDnsComputerName
		length += len(targetDomain) + 4  // MsvAvDnsDomainName
		length += 8 + 4                  // MsvAvTimestamp
		length += 4                      // MsvAvEOL
	}

	cmsg = make([]byte, off+length)

	copy(cmsg[:8], signature)
	binary.LittleEndian.PutUint32(cmsg[8:12], NtLmChallenge)
	binary.LittleEndian.PutUint32(cmsg[20:24], flags)

	if targetName != nil && flags&NTLMSSP_REQUEST_TARGET != 0 {
		length := copy(cmsg[off:off+len(targetName)], targetName)
		binary.LittleEndian.PutUint16(cmsg[12:14], uint16(length))
		binary.LittleEndian.PutUint16(cmsg[14:16], uint16(length))
		binary.LittleEndian.PutUint32(cmsg[16:20], uint32(off))
		off += length
	}

	if flags&NTLMSSP_NEGOTIATE_TARGET_INFO != 0 {
		offset := off
		binary.LittleEndian.PutUint16(cmsg[offset:offset+2], MsvAvNbComputerName)
		binary.LittleEndian.PutUint16(cmsg[offset+2:offset+4], uint16(len(targetName)))
		copy(cmsg[offset+4:offset+4+len(targetName)], targetName)
		length := 4 + len(targetName)
		offset += length

		binary.LittleEndian.PutUint16(cmsg[offset:offset+2], MsvAvNbDomainName)
		binary.LittleEndian.PutUint16(cmsg[offset+2:offset+4], uint16(len(targetName)))
		copy(cmsg[offset+4:offset+4+len(targetName)], targetName)
		length += 4 + len(targetName)
		offset += 4 + len(targetName)

		binary.LittleEndian.PutUint16(cmsg[offset:offset+2], MsvAvDnsComputerName)
		binary.LittleEndian.PutUint16(cmsg[offset+2:offset+4], uint16(len(targetNameLow)))
		copy(cmsg[offset+4:offset+4+len(targetNameLow)], targetNameLow)
		length += 4 + len(targetNameLow)
		offset += 4 + len(targetNameLow)

		binary.LittleEndian.PutUint16(cmsg[offset:offset+2], MsvAvDnsDomainName)
		binary.LittleEndian.PutUint16(cmsg[offset+2:offset+4], uint16(len(targetDomain)))
		copy(cmsg[offset+4:offset+4+len(targetDomain)], targetDomain)
		length += 4 + len(targetDomain)
		offset += 4 + len(targetDomain)

		binary.LittleEndian.PutUint16(cmsg[offset:offset+2], MsvAvTimestamp)
		binary.LittleEndian.PutUint16(cmsg[offset+2:offset+4], 8)
		binary.LittleEndian.PutUint64(cmsg[offset+4:offset+12], utils.UnixToFiletime(time.Now()))
		length += 12
		offset += 12

		copy(cmsg[offset:offset+4], []byte{0x00, 0x00, 0x00, 0x00}) // AvId: MsvAvEOL, AvLen: 0
		length += 4
		binary.LittleEndian.PutUint16(cmsg[40:42], uint16(length))
		binary.LittleEndian.PutUint16(cmsg[42:44], uint16(length))
		binary.LittleEndian.PutUint32(cmsg[44:48], uint32(off))
	}

	frand.Read(cmsg[24:32])

	if flags&NTLMSSP_NEGOTIATE_VERSION != 0 {
		copy(cmsg[48:56], version)
	}

	s.cmsg = cmsg

	return cmsg, nil
}

// Authenticate processes the client's challenge received in the SMB2_SESSION_SETUP request Part 2.
func (s *Server) Authenticate(amsg []byte) (err error) {
	//        AuthenticateMessage
	//   0-8: Signature
	//  8-12: MessageType
	// 12-20: LmChallengeResponseFields
	// 20-28: NtChallengeResponseFields
	// 28-36: DomainNameFields
	// 36-44: UserNameFields
	// 44-52: WorkstationFields
	// 52-60: EncryptedRandomSessionKeyFields
	// 60-64: NegotiateFlags
	// 64-72: Version
	// 72-88: MIC
	//   88-: Payload

	if len(amsg) < 64 {
		return errors.New("message is too short")
	}

	if !bytes.Equal(amsg[:8], signature) {
		return errors.New("invalid signature")
	}

	if binary.LittleEndian.Uint32(amsg[8:12]) != NtLmAuthenticate {
		return errors.New("invalid message type")
	}

	flags := binary.LittleEndian.Uint32(amsg[60:64])

	ntChallengeResponseLen := binary.LittleEndian.Uint16(amsg[20:22])    // amsg.NtChallengeResponseLen
	ntChallengeResponseMaxLen := binary.LittleEndian.Uint16(amsg[22:24]) // amsg.NtChallengeResponseMaxLen
	if ntChallengeResponseMaxLen < ntChallengeResponseLen {
		return errors.New("invalid NT challenge format")
	}
	ntChallengeResponseBufferOffset := binary.LittleEndian.Uint32(amsg[24:28]) // amsg.NtChallengeResponseBufferOffset
	if !fits(uint64(ntChallengeResponseBufferOffset), uint64(ntChallengeResponseLen), uint64(len(amsg))) {
		return errors.New("invalid NT challenge format")
	}
	ntChallengeResponse := amsg[ntChallengeResponseBufferOffset : ntChallengeResponseBufferOffset+uint32(ntChallengeResponseLen)] // amsg.NtChallengeResponse

	domainNameLen := binary.LittleEndian.Uint16(amsg[28:30])    // amsg.DomainNameLen
	domainNameMaxLen := binary.LittleEndian.Uint16(amsg[30:32]) // amsg.DomainNameMaxLen
	if domainNameMaxLen < domainNameLen {
		return errors.New("invalid domain name format")
	}
	domainNameBufferOffset := binary.LittleEndian.Uint32(amsg[32:36]) // amsg.DomainNameBufferOffset
	if !fits(uint64(domainNameBufferOffset), uint64(domainNameLen), uint64(len(amsg))) {
		return errors.New("invalid domain name format")
	}
	domainName := amsg[domainNameBufferOffset : domainNameBufferOffset+uint32(domainNameLen)] // amsg.DomainName

	userNameLen := binary.LittleEndian.Uint16(amsg[36:38])    // amsg.UserNameLen
	userNameMaxLen := binary.LittleEndian.Uint16(amsg[38:40]) // amsg.UserNameMaxLen
	if userNameMaxLen < userNameLen {
		return errors.New("invalid user name format")
	}
	userNameBufferOffset := binary.LittleEndian.Uint32(amsg[40:44]) // amsg.UserNameBufferOffset
	if !fits(uint64(userNameBufferOffset), uint64(userNameLen), uint64(len(amsg))) {
		return errors.New("invalid user name format")
	}
	userName := amsg[userNameBufferOffset : userNameBufferOffset+uint32(userNameLen)] // amsg.UserName

	encryptedRandomSessionKeyLen := binary.LittleEndian.Uint16(amsg[52:54])    // amsg.EncryptedRandomSessionKeyLen
	encryptedRandomSessionKeyMaxLen := binary.LittleEndian.Uint16(amsg[54:56]) // amsg.EncryptedRandomSessionKeyMaxLen
	if encryptedRandomSessionKeyMaxLen < encryptedRandomSessionKeyLen {
		return errors.New("invalid session key format")
	}
	encryptedRandomSessionKeyBufferOffset := binary.LittleEndian.Uint32(amsg[56:60]) // amsg.EncryptedRandomSessionKeyBufferOffset
	if !fits(uint64(encryptedRandomSessionKeyBufferOffset), uint64(encryptedRandomSessionKeyLen), uint64(len(amsg))) {
		return errors.New("invalid session key format")
	}
	encryptedRandomSessionKey := amsg[encryptedRandomSessionKeyBufferOffset : encryptedRandomSessionKeyBufferOffset+uint32(encryptedRandomSessionKeyLen)] // amsg.EncryptedRandomSessionKey

	if len(userName) != 0 || len(ntChallengeResponse) != 0 {
		user := strings.ToLower(utils.DecodeToString(userName))
		var domain string
		if len(domainName) != 0 {
			domain = strings.ToLower(utils.DecodeToString(domainName))
		}

		// A client whose user ticked a guest box sends the name "guest" and no
		// workgroup, having no field to put one in, so there is no account for
		// it to match. Such a login is let in as anonymous, which is the
		// identity that belongs to no workgroup, if the server admits those at
		// all. A guest account that a workgroup does hold is unaffected: it
		// resolves below and authenticates like any other.
		guestLogin := s.anonymous && user == stores.GuestAccount
		if !s.anonymous && user == stores.GuestAccount && domain == "" {
			return ErrNoCredential
		}

		// The account lookup, and every consumer of the session below it, keys the workgroup by
		// its UUID, while a client logs in with whatever it was handed: the UUID of the
		// workgroup, or the name of a named one. The name is turned into the UUID here, so that
		// nothing downstream has to know that a workgroup can be referred to two ways.
		workgroup, err := s.resolveWorkgroup(domain)
		if err != nil {
			if guestLogin {
				return s.anonymousSession(flags, amsg, true)
			}
			return err
		}

		acc, err := s.accounts.FindAccount(user, workgroup)
		if err != nil {
			if guestLogin {
				return s.anonymousSession(flags, amsg, true)
			}
			return err
		}
		if st, ok := s.accounts.(suspender); ok {
			if suspended, err := st.WorkgroupSuspended(workgroup); err == nil && suspended {
				return ErrSuspended
			}
		}

		// A lookup that came back with nothing must never reach the comparison below. The key
		// it would be built from is NTOWFv2 over a nil hash, and the user name and domain that
		// go into it are both the client's own: the whole of it is computable by whoever is
		// asking, so every unknown user would authenticate. The store reports this as
		// ErrAccountNotFound and is caught above; this is here so that a store that ever goes
		// back to reporting it as a zero Account fails closed.
		if len(acc.NTHash) == 0 {
			return errors.New("login failure")
		}

		// The response has to be long enough to hold the parts that are read out of it before
		// anything about it is checked. Everything below this line runs on a message from a
		// client that has proved nothing yet — a user name is all it takes to get here, and a
		// user name is not a secret — so a response cut short reached past its own end and ended
		// the process, nothing in the read path recovering.
		if len(ntChallengeResponse) < ntlmv2ResponseMinSize {
			return errors.New("login failure")
		}

		// The server has to have issued the challenge that this response answers. A connection
		// that was never asked for one has nothing to compare against, and a client chooses
		// which leg of the exchange it is sending: an authenticate arriving first would read the
		// challenge out of a buffer that was never filled in.
		if len(s.cmsg) < 32 {
			return errors.New("login failure")
		}

		expectedNtChallengeResponse := make([]byte, len(ntChallengeResponse))
		ntlmv2ClientChallenge := ntChallengeResponse[16:]
		USER := utils.EncodeStringToBytes(strings.ToUpper(user))
		h := hmac.New(md5.New, ntowfv2Hash(USER, acc.NTHash, domainName))
		serverChallenge := s.cmsg[24:32]
		timeStamp := ntlmv2ClientChallenge[8:16]
		clientChallenge := ntlmv2ClientChallenge[16:24]
		targetInfo := ntlmv2ClientChallenge[28:]
		encodeNtlmv2Response(expectedNtChallengeResponse, h, serverChallenge, clientChallenge, timeStamp, bytesEncoder(targetInfo))
		if !bytes.Equal(ntChallengeResponse, expectedNtChallengeResponse) {
			return errors.New("login failure")
		}

		session := new(Session)

		session.isClientSide = false

		session.user = user
		session.domain = workgroup
		session.guest = acc.Passwordless()
		session.negotiateFlags = flags

		h.Reset()
		h.Write(ntChallengeResponse[:16])
		sessionBaseKey := h.Sum(nil)

		keyExchangeKey := sessionBaseKey // if ntlm version == 2

		if flags&NTLMSSP_NEGOTIATE_KEY_EXCH != 0 {
			// The key that comes back is sixteen bytes, and the client says how long the one it
			// sent is. A longer one has nowhere to be written and takes the stream cipher past
			// the end of what it was given; a shorter one leaves the rest of the key as the
			// zeroes it was made with, which is not a key either side agreed on.
			if len(encryptedRandomSessionKey) != 16 {
				return errors.New("login failure")
			}

			session.exportedSessionKey = make([]byte, 16)
			cipher, err := rc4.NewCipher(keyExchangeKey)
			if err != nil {
				return err
			}
			cipher.XORKeyStream(session.exportedSessionKey, encryptedRandomSessionKey)
		} else {
			session.exportedSessionKey = keyExchangeKey
		}

		if infoMap, ok := parseAvPairs(targetInfo); ok {
			// The pairs carry their own lengths, and the flags are read as four bytes whatever
			// length the pair claimed. One shorter than that is read past the end of.
			avFlags, hasFlags := infoMap[MsvAvFlags]
			if hasFlags && len(avFlags) >= 4 && binary.LittleEndian.Uint32(avFlags)&0x02 != 0 {
				// The check sits at a fixed place behind the header, and where that falls
				// depends on whether a version was negotiated. A message that stops before it
				// cannot be carrying one.
				off := 64
				if flags&NTLMSSP_NEGOTIATE_VERSION != 0 {
					off = 72
				}
				if len(amsg) < off+16 {
					return errors.New("login failure")
				}

				MIC := make([]byte, 16)
				copy(MIC, amsg[off:off+16])
				copy(amsg[off:off+16], zero[:])
				h = hmac.New(md5.New, session.exportedSessionKey)
				h.Write(s.nmsg)
				h.Write(s.cmsg)
				h.Write(amsg)
				if !bytes.Equal(MIC, h.Sum(nil)) {
					return errors.New("login failure")
				}
			}
		}

		{
			session.clientSigningKey = signKey(flags, session.exportedSessionKey, true)
			session.serverSigningKey = signKey(flags, session.exportedSessionKey, false)

			session.clientHandle, err = rc4.NewCipher(sealKey(flags, session.exportedSessionKey, true))
			if err != nil {
				return err
			}

			session.serverHandle, err = rc4.NewCipher(sealKey(flags, session.exportedSessionKey, false))
			if err != nil {
				return err
			}
		}

		s.session = session
		s.amsg = amsg

		return nil
	}

	// A credential with nothing in it is the anonymous login: no user, no
	// domain, and no response to verify.
	if !s.anonymous {
		return ErrNoCredential
	}

	return s.anonymousSession(flags, amsg, false)
}

// anonymousSession establishes a session with no identity behind it. There is
// no key material either, so it is left with a zero one, which is what keeps
// the session out of signing and encryption ([MS-SMB2] 3.3.5.5.3). guest marks
// a client that asked to be let in as a guest, which is what it is told it is.
func (s *Server) anonymousSession(flags uint32, amsg []byte, guest bool) (err error) {
	session := new(Session)
	session.isClientSide = false
	session.anonymous = true
	session.guest = guest
	session.negotiateFlags = flags
	session.exportedSessionKey = make([]byte, 16)

	session.clientSigningKey = signKey(flags, session.exportedSessionKey, true)
	session.serverSigningKey = signKey(flags, session.exportedSessionKey, false)
	if session.clientHandle, err = rc4.NewCipher(sealKey(flags, session.exportedSessionKey, true)); err != nil {
		return err
	}
	if session.serverHandle, err = rc4.NewCipher(sealKey(flags, session.exportedSessionKey, false)); err != nil {
		return err
	}

	s.session = session
	s.amsg = amsg

	return nil
}

// Signature generates a signature of an NTLM AUTHENTICATE message. It returns nothing until an
// authentication has succeeded, there being no session key to sign with before then.
func (s *Server) Signature() []byte {
	if s.session == nil || len(s.amsg) < 64 {
		return nil
	}

	off := 64
	flags := binary.LittleEndian.Uint32(s.amsg[60:64])
	if flags&NTLMSSP_NEGOTIATE_VERSION != 0 {
		off = 72
	}

	if len(s.amsg) < off+16 {
		return nil
	}

	h := hmac.New(md5.New, s.session.SessionKey())
	h.Reset()
	h.Write(s.nmsg)
	h.Write(s.cmsg)
	h.Write(s.amsg[:off])
	h.Write(zero[:])
	h.Write(s.amsg[off+16:])

	return h.Sum(nil)
}

// Session returns the NTLM server's authentication session.
func (s *Server) Session() *Session {
	return s.session
}
