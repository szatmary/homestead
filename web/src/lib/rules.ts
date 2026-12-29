// The rules the server enforces on the setup code, on a new password, and on
// a secret's value (public.proto: SetupServiceCompleteRequest,
// AuthServiceChangePasswordRequest, SecretsService).
// The forms check them before sending, to say what is wrong at once; the
// server still checks every one.

const SETUP_CODE_LENGTH = 8;
const PASSWORD_MIN_CHARACTERS = 8;
const PASSWORD_MAX_BYTES = 1024;
const SECRET_MAX_BYTES = 64 * 1024;

// The setup code is eight characters. The server takes it in either case.
export function setupCodeProblem(code: string): string | null {
  if (code.length !== SETUP_CODE_LENGTH) {
    return `The setup code is ${SETUP_CODE_LENGTH} characters; this is ${code.length}.`;
  }
  return null;
}

// A new password is at least 8 characters (Unicode code points) and at most
// 1024 bytes of UTF-8, and the user typed it the same way twice.
export function newPasswordProblem(password: string, repeated: string): string | null {
  const characters = [...password].length;
  if (characters < PASSWORD_MIN_CHARACTERS) {
    return `A password needs at least ${PASSWORD_MIN_CHARACTERS} characters; this has ${characters}.`;
  }
  const size = new TextEncoder().encode(password).length;
  if (size > PASSWORD_MAX_BYTES) {
    return `A password can be at most ${PASSWORD_MAX_BYTES} bytes; this is ${size}.`;
  }
  if (password !== repeated) return "The two passwords differ.";
  return null;
}

// A secret's value is 1 byte to 64 KiB; size is its bytes.
export function secretValueProblem(size: number): string | null {
  if (size === 0) return "The value is empty.";
  if (size > SECRET_MAX_BYTES) return "The value is over 64 KiB.";
  return null;
}
