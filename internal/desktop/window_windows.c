#define WIN32_LEAN_AND_MEAN
#include <windows.h>
#include <windowsx.h>

typedef struct { int kind, down, buttons, x, y; unsigned int key; } input_event;
enum { QUIT=1, EXPOSE, KEYBOARD, POINTER, FOCUS_LOST };

static HWND window;
static BITMAPINFO bitmap;
static input_event pending;
static unsigned int keys[256];
static int repaint, wheel;

static unsigned int keysym(UINT vk, LPARAM code) {
    switch (vk) {
    case VK_BACK: return 0xff08;
    case VK_TAB: return 0xff09;
    case VK_RETURN: return (code & (1<<24)) ? 0xff8d : 0xff0d;
    case VK_ESCAPE: return 0xff1b;
    case VK_HOME: return 0xff50;
    case VK_LEFT: return 0xff51;
    case VK_UP: return 0xff52;
    case VK_RIGHT: return 0xff53;
    case VK_DOWN: return 0xff54;
    case VK_PRIOR: return 0xff55;
    case VK_NEXT: return 0xff56;
    case VK_END: return 0xff57;
    case VK_INSERT: return 0xff63;
    case VK_DELETE: return 0xffff;
    case VK_SHIFT: return 0xffe1;
    case VK_CONTROL: return 0xffe3;
    case VK_CAPITAL: return 0xffe5;
    case VK_MENU: return (code & (1<<24)) ? 0xfe03 : 0xffe9;
    case VK_LWIN: return 0xffeb;
    case VK_RWIN: return 0xffec;
    }
    if (vk >= VK_F1 && vk <= VK_F24) return 0xffbe + vk - VK_F1;
    BYTE state[256];
    WCHAR text[4];
    if (!GetKeyboardState(state)) return 0;
    if (!(state[VK_RMENU] & 128)) {
        state[VK_CONTROL] = state[VK_LCONTROL] = state[VK_RCONTROL] = 0;
        state[VK_MENU] = state[VK_LMENU] = 0;
    }
    int n = ToUnicode(vk, (code>>16)&255, state, text, 4, 0);
    if (n != 1 || text[0] < 32) return 0;
    return text[0] <= 255 ? text[0] : 0x01000000u | text[0];
}

// Use the same image bounds for drawing and hit testing during negotiation.
static RECT viewport(RECT client) {
    int w = bitmap.bmiHeader.biWidth, h = -bitmap.bmiHeader.biHeight;
    int dw = client.right, dh = client.bottom;
    if (dw*h > dh*w) dw = MulDiv(dh,w,h);
    else dh = MulDiv(dw,h,w);
    int x = (client.right-dw)/2, y = (client.bottom-dh)/2;
    return (RECT){x,y,x+max(1,dw),y+max(1,dh)};
}

static LRESULT CALLBACK procedure(HWND hwnd, UINT msg, WPARAM w, LPARAM l) {
    switch (msg) {
    case WM_GETMINMAXINFO: {
        MINMAXINFO *limits = (MINMAXINFO *)l;
        RECT minSize = {0,0,640,400};
        AdjustWindowRect(&minSize, WS_OVERLAPPEDWINDOW, FALSE);
        limits->ptMinTrackSize = (POINT){minSize.right-minSize.left,minSize.bottom-minSize.top};
        return 0;
    }
    case WM_DPICHANGED: {
        RECT *r = (RECT *)l;
        SetWindowPos(hwnd,NULL,r->left,r->top,r->right-r->left,r->bottom-r->top,
                     SWP_NOZORDER | SWP_NOACTIVATE);
        return 0;
    }
    case WM_SIZE: repaint=1; return 0;
    case WM_SETCURSOR:
        if (LOWORD(l) == HTCLIENT) {
            SetCursor(NULL); // TigerVNC composites the guest cursor.
            return TRUE;
        }
        break;
    case WM_ERASEBKGND: return 1;
    case WM_PAINT:
        ValidateRect(hwnd, NULL);
        repaint = 1;
        return 0;
    case WM_DESTROY: PostQuitMessage(0); return 0;
    case WM_KILLFOCUS:
        ZeroMemory(keys, sizeof(keys));
        pending = (input_event){.kind=FOCUS_LOST};
        return 0;
    case WM_KEYDOWN: case WM_SYSKEYDOWN:
    case WM_KEYUP: case WM_SYSKEYUP: {
        if (w >= 256 || (msg == WM_SYSKEYDOWN && w == VK_F4))
            return DefWindowProcW(hwnd, msg, w, l);
        int down = msg == WM_KEYDOWN || msg == WM_SYSKEYDOWN;
        if (down) keys[w] = keysym(w, l);
        if (keys[w]) pending = (input_event){.kind=KEYBOARD, .key=keys[w], .down=down};
        if (!down) keys[w] = 0;
        return 0;
    }
    case WM_MOUSEMOVE: case WM_MOUSEWHEEL:
    case WM_LBUTTONUP: case WM_LBUTTONDOWN:
    case WM_MBUTTONUP: case WM_MBUTTONDOWN:
    case WM_RBUTTONUP: case WM_RBUTTONDOWN: {
        RECT rect;
        GetClientRect(hwnd, &rect);
        if (!rect.right || !rect.bottom) return 0;
        POINT pt = {GET_X_LPARAM(l), GET_Y_LPARAM(l)};
        RECT dest = viewport(rect);
        int mask = (!!(w&MK_LBUTTON)) | (!!(w&MK_MBUTTON)<<1) | (!!(w&MK_RBUTTON)<<2);
        if (msg == WM_MOUSEWHEEL) {
            ScreenToClient(hwnd, &pt);
            mask |= GET_WHEEL_DELTA_WPARAM(w) > 0 ? 8 : 16;
            wheel = 1;
        } else if (mask) SetCapture(hwnd);
        else if (GetCapture() == hwnd) ReleaseCapture();
        pending = (input_event){.kind=POINTER, .buttons=mask,
            .x=(pt.x-dest.left)*bitmap.bmiHeader.biWidth/(dest.right-dest.left),
            .y=-(pt.y-dest.top)*bitmap.bmiHeader.biHeight/(dest.bottom-dest.top)};
        return 0;
    }
    }
    return DefWindowProcW(hwnd,msg,w,l);
}

int desktop_open(int width, int height) {
    // The viewer owns its UI thread. Use physical pixels across monitors.
    typedef HANDLE (WINAPI *set_dpi_context)(HANDLE);
    set_dpi_context setDpi = (set_dpi_context)GetProcAddress(
        GetModuleHandleW(L"user32.dll"), "SetThreadDpiAwarenessContext");
    if (!setDpi || !setDpi(DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2)) SetProcessDPIAware();
    WNDCLASSW cls = {.lpfnWndProc=procedure, .hInstance=GetModuleHandleW(NULL),
        .lpszClassName=L"ContainDesktop", .hIcon=LoadIconW(NULL, MAKEINTRESOURCEW(32512))};
    if (!RegisterClassW(&cls)) return 0;
    bitmap.bmiHeader = (BITMAPINFOHEADER){.biSize=sizeof(BITMAPINFOHEADER),
        .biWidth=width, .biHeight=-height, .biPlanes=1, .biBitCount=32, .biCompression=BI_RGB};
    RECT r = {0,0,width,height};
    AdjustWindowRect(&r, WS_OVERLAPPEDWINDOW, FALSE);
    window = CreateWindowExW(0, cls.lpszClassName, L"contain", WS_OVERLAPPEDWINDOW,
        CW_USEDEFAULT, CW_USEDEFAULT, min(r.right-r.left, GetSystemMetrics(SM_CXSCREEN)),
        min(r.bottom-r.top, GetSystemMetrics(SM_CYSCREEN)-64), NULL,NULL,cls.hInstance,NULL);
    if (!window) return 0;
    return 1;
}

input_event desktop_poll(void) {
    if (wheel) {
        wheel=0;
        pending.buttons &= 7;
        return pending;
    }
    pending.kind=0;
    MSG msg;
    while (!pending.kind && PeekMessageW(&msg,NULL,0,0,PM_REMOVE)) {
        if (msg.message == WM_QUIT) return (input_event){.kind=QUIT};
        DispatchMessageW(&msg);
    }
    if (!pending.kind && repaint) {
        repaint=0;
        pending.kind=EXPOSE;
    }
    return pending;
}

void desktop_area(int *width, int *height) {
    RECT client = {0};
    if (!IsIconic(window)) GetClientRect(window, &client);
    *width = client.right;
    *height = client.bottom;
}

void desktop_draw(void *pixels, int width, int height) {
    bitmap.bmiHeader.biWidth = width;
    bitmap.bmiHeader.biHeight = -height;
    if (!IsWindowVisible(window)) ShowWindow(window, SW_SHOWNORMAL);
    RECT client;
    if (IsIconic(window) || !GetClientRect(window, &client) ||
        !client.right || !client.bottom) return;

    HDC dc = GetDC(window);
    if (!dc) return;
    if (client.right == width && client.bottom == height) {
        SetDIBitsToDevice(dc,0,0,width,height,0,0,0,height,pixels,&bitmap,DIB_RGB_COLORS);
    } else {
        // Keep the last frame visible until the new X11 mode arrives.
        RECT dest = viewport(client);
        int w = dest.right-dest.left, h = dest.bottom-dest.top;
        PatBlt(dc,0,0,client.right,dest.top,BLACKNESS);
        PatBlt(dc,0,dest.bottom,client.right,client.bottom-dest.bottom,BLACKNESS);
        PatBlt(dc,0,dest.top,dest.left,h,BLACKNESS);
        PatBlt(dc,dest.right,dest.top,client.right-dest.right,h,BLACKNESS);
        SetStretchBltMode(dc,HALFTONE);
        SetBrushOrgEx(dc,0,0,NULL);
        StretchDIBits(dc,dest.left,dest.top,w,h,0,0,width,height,
                      pixels,&bitmap,DIB_RGB_COLORS,SRCCOPY);
    }
    ReleaseDC(window,dc);
}

void desktop_close(void) {
    DestroyWindow(window);
}
