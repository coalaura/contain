// The UI thread owns all DXGI and D3D resources. Only the wake event is
// shared with the Go reader and writer, which serialize it with close.
#define WIN32_LEAN_AND_MEAN
#define COBJMACROS
#include <windows.h>
#include <d3d11.h>
#include <d3dcompiler.h>
#include <dxgi1_3.h>

static struct {
    ID3D11Device *device;
    ID3D11DeviceContext *ctx;
    IDXGISwapChain2 *chain;
    ID3D11Texture2D *desktop;
    ID3D11ShaderResourceView *view;
    ID3D11VertexShader *vertex;
    ID3D11PixelShader *pixel;
    ID3D11SamplerState *sampler;
    HANDLE latency;
    int width, height, outputW, outputH;
    int ready, warp;
} gpu;

#define RELEASE(p) do { if (p) { IUnknown_Release((IUnknown *)(p)); (p) = NULL; } } while (0)

void present_close(void) {
    if (gpu.ctx) ID3D11DeviceContext_ClearState(gpu.ctx);
    RELEASE(gpu.view);
    RELEASE(gpu.desktop);
    RELEASE(gpu.sampler);
    RELEASE(gpu.pixel);
    RELEASE(gpu.vertex);
    if (gpu.latency) CloseHandle(gpu.latency);
    RELEASE(gpu.chain);
    if (gpu.ctx) ID3D11DeviceContext_Flush(gpu.ctx);
    RELEASE(gpu.ctx);
    RELEASE(gpu.device);
    ZeroMemory(&gpu, sizeof(gpu));
}

// The normal path is an exact GPU copy. Use a single full-screen triangle
// only while fitting a frame to a different-sized client area.
static HRESULT create_scaler(void) {
    static const char source[] =
        "struct V { float4 pos : SV_Position; float2 uv : TEXCOORD0; };"
        "V vs(uint id : SV_VertexID) {"
        "  V v; v.uv = float2((id << 1) & 2, id & 2);"
        "  v.pos = float4(v.uv * float2(2,-2) + float2(-1,1), 0, 1); return v;"
        "}"
        "Texture2D frame : register(t0); SamplerState smp : register(s0);"
        "float4 ps(V v) : SV_Target { return float4(frame.Sample(smp, v.uv).rgb, 1); }";
    ID3DBlob *code = NULL;
    HRESULT hr = D3DCompile(source, sizeof(source)-1, NULL, NULL, NULL,
                            "vs", "vs_4_0", 0, 0, &code, NULL);
    if (FAILED(hr)) return hr;
    hr = ID3D11Device_CreateVertexShader(gpu.device, ID3D10Blob_GetBufferPointer(code),
        ID3D10Blob_GetBufferSize(code), NULL, &gpu.vertex);
    RELEASE(code);
    if (FAILED(hr)) return hr;
    hr = D3DCompile(source, sizeof(source)-1, NULL, NULL, NULL,
                    "ps", "ps_4_0", 0, 0, &code, NULL);
    if (FAILED(hr)) return hr;
    hr = ID3D11Device_CreatePixelShader(gpu.device, ID3D10Blob_GetBufferPointer(code),
        ID3D10Blob_GetBufferSize(code), NULL, &gpu.pixel);
    RELEASE(code);
    if (FAILED(hr)) return hr;

    D3D11_SAMPLER_DESC sampler = {
        .Filter = D3D11_FILTER_MIN_MAG_LINEAR_MIP_POINT,
        .AddressU = D3D11_TEXTURE_ADDRESS_CLAMP, .AddressV = D3D11_TEXTURE_ADDRESS_CLAMP,
        .AddressW = D3D11_TEXTURE_ADDRESS_CLAMP, .ComparisonFunc = D3D11_COMPARISON_NEVER,
        .MaxAnisotropy = 1, .MaxLOD = D3D11_FLOAT32_MAX
    };
    return ID3D11Device_CreateSamplerState(gpu.device, &sampler, &gpu.sampler);
}

HRESULT present_open(HWND hwnd) {
    IDXGIDevice *dxgi = NULL;
    IDXGIAdapter *adapter = NULL;
    IDXGIFactory2 *factory = NULL;
    IDXGISwapChain1 *swap = NULL;
    DXGI_SWAP_CHAIN_DESC1 desc = {
        .Format = DXGI_FORMAT_B8G8R8A8_UNORM, .SampleDesc = {1, 0},
        .BufferUsage = DXGI_USAGE_RENDER_TARGET_OUTPUT, .BufferCount = 2,
        .Scaling = DXGI_SCALING_STRETCH, .SwapEffect = DXGI_SWAP_EFFECT_FLIP_DISCARD,
        .AlphaMode = DXGI_ALPHA_MODE_IGNORE,
        .Flags = DXGI_SWAP_CHAIN_FLAG_FRAME_LATENCY_WAITABLE_OBJECT
    };

    HRESULT hr = D3D11CreateDevice(NULL, D3D_DRIVER_TYPE_HARDWARE, NULL,
        D3D11_CREATE_DEVICE_BGRA_SUPPORT, NULL, 0, D3D11_SDK_VERSION,
        &gpu.device, NULL, &gpu.ctx);
    if (FAILED(hr)) {
        gpu.warp = 1;
        hr = D3D11CreateDevice(NULL, D3D_DRIVER_TYPE_WARP, NULL,
            D3D11_CREATE_DEVICE_BGRA_SUPPORT, NULL, 0, D3D11_SDK_VERSION,
            &gpu.device, NULL, &gpu.ctx);
        if (FAILED(hr)) goto done;
    }
    hr = create_scaler();
    if (FAILED(hr)) goto done;
    hr = ID3D11Device_QueryInterface(gpu.device, &IID_IDXGIDevice, (void **)&dxgi);
    if (FAILED(hr)) goto done;
    hr = IDXGIDevice_GetAdapter(dxgi, &adapter);
    if (FAILED(hr)) goto done;
    hr = IDXGIAdapter_GetParent(adapter, &IID_IDXGIFactory2, (void **)&factory);
    if (FAILED(hr)) goto done;
    hr = IDXGIFactory2_CreateSwapChainForHwnd(factory, (IUnknown *)gpu.device, hwnd,
        &desc, NULL, NULL, &swap);
    if (FAILED(hr)) goto done;
    IDXGIFactory2_MakeWindowAssociation(factory, hwnd, DXGI_MWA_NO_ALT_ENTER);
    hr = IDXGISwapChain1_QueryInterface(swap, &IID_IDXGISwapChain2, (void **)&gpu.chain);
    if (FAILED(hr)) goto done;
    hr = IDXGISwapChain2_SetMaximumFrameLatency(gpu.chain, 1);
    if (FAILED(hr)) goto done;
    gpu.latency = IDXGISwapChain2_GetFrameLatencyWaitableObject(gpu.chain);
    if (!gpu.latency) hr = E_FAIL;
    RECT client;
    if (GetClientRect(hwnd, &client)) {
        gpu.outputW = client.right;
        gpu.outputH = client.bottom;
    }
done:
    RELEASE(swap);
    RELEASE(factory);
    RELEASE(adapter);
    RELEASE(dxgi);
    if (FAILED(hr)) present_close();
    return hr;
}

int present_warp(void) { return gpu.warp; }

// Retain a permit until Present actually consumes it. Include the first
// frame and never block the message pump just to wait for the display.
int present_ready(void) {
    if (!gpu.ready && WaitForSingleObject(gpu.latency, 0) == WAIT_OBJECT_0)
        gpu.ready = 1;
    return gpu.ready;
}

int present_wait(HANDLE wake, DWORD timeout) {
    HANDLE events[] = {wake, gpu.latency};
    DWORD count = gpu.ready ? 1 : 2;
    DWORD result = MsgWaitForMultipleObjectsEx(count, events, timeout, QS_ALLINPUT, MWMO_INPUTAVAILABLE);
    if (count == 2 && result == WAIT_OBJECT_0 + 1) gpu.ready = 1;
    return result != WAIT_FAILED;
}

static HRESULT upload(const BYTE *pixels, int width, int height, const RECT *dirty, int count) {
    if (!gpu.desktop || gpu.width != width || gpu.height != height) {
        RELEASE(gpu.view);
        RELEASE(gpu.desktop);
        D3D11_TEXTURE2D_DESC desc = {
            .Width = width, .Height = height, .MipLevels = 1, .ArraySize = 1,
            .Format = DXGI_FORMAT_B8G8R8A8_UNORM, .SampleDesc = {1, 0},
            .Usage = D3D11_USAGE_DEFAULT, .BindFlags = D3D11_BIND_SHADER_RESOURCE
        };
        D3D11_SUBRESOURCE_DATA init = {pixels, (UINT)width*4, 0};
        HRESULT hr = ID3D11Device_CreateTexture2D(gpu.device, &desc, &init, &gpu.desktop);
        if (FAILED(hr)) return hr;
        gpu.width = width;
        gpu.height = height;
        return ID3D11Device_CreateShaderResourceView(gpu.device, (ID3D11Resource *)gpu.desktop,
                                                     NULL, &gpu.view);
    }
    for (int i = 0; i < count; ++i) {
        RECT r = dirty[i];
        D3D11_BOX box = {r.left, r.top, 0, r.right, r.bottom, 1};
        ID3D11DeviceContext_UpdateSubresource(gpu.ctx, (ID3D11Resource *)gpu.desktop,
            0, &box, pixels + 4*(r.top*width+r.left), width*4, 0);
    }
    return S_OK;
}

static HRESULT scale(ID3D11Texture2D *back, RECT dest) {
    ID3D11RenderTargetView *target = NULL;
    HRESULT hr = ID3D11Device_CreateRenderTargetView(gpu.device, (ID3D11Resource *)back, NULL, &target);
    if (FAILED(hr)) return hr;
    const float black[4] = {0, 0, 0, 1};
    D3D11_VIEWPORT viewport = {dest.left, dest.top, dest.right-dest.left, dest.bottom-dest.top, 0, 1};
    ID3D11DeviceContext *ctx = gpu.ctx;
    ID3D11DeviceContext_ClearRenderTargetView(ctx, target, black);
    ID3D11DeviceContext_OMSetRenderTargets(ctx, 1, &target, NULL);
    ID3D11DeviceContext_RSSetViewports(ctx, 1, &viewport);
    ID3D11DeviceContext_IASetPrimitiveTopology(ctx, D3D11_PRIMITIVE_TOPOLOGY_TRIANGLELIST);
    ID3D11DeviceContext_VSSetShader(ctx, gpu.vertex, NULL, 0);
    ID3D11DeviceContext_PSSetShader(ctx, gpu.pixel, NULL, 0);
    ID3D11DeviceContext_PSSetSamplers(ctx, 0, 1, &gpu.sampler);
    ID3D11DeviceContext_PSSetShaderResources(ctx, 0, 1, &gpu.view);
    ID3D11DeviceContext_Draw(ctx, 3, 0);
    ID3D11ShaderResourceView *empty = NULL;
    ID3D11DeviceContext_PSSetShaderResources(ctx, 0, 1, &empty);
    ID3D11DeviceContext_OMSetRenderTargets(ctx, 0, NULL, NULL);
    RELEASE(target);
    return S_OK;
}

HRESULT present_frame(HWND hwnd, const BYTE *pixels, int width, int height, RECT dest,
                      const RECT *dirty, int count) {
    RECT area;
    if (!GetClientRect(hwnd, &area)) return E_FAIL;
    if (area.right <= 0 || area.bottom <= 0) return S_OK;
    HRESULT hr;
    if (area.right != gpu.outputW || area.bottom != gpu.outputH) {
        hr = IDXGISwapChain2_ResizeBuffers(gpu.chain, 0, area.right, area.bottom,
            DXGI_FORMAT_UNKNOWN, DXGI_SWAP_CHAIN_FLAG_FRAME_LATENCY_WAITABLE_OBJECT);
        if (FAILED(hr)) return hr;
        gpu.outputW = area.right;
        gpu.outputH = area.bottom;
    }
    hr = upload(pixels, width, height, dirty, count);
    if (FAILED(hr)) return hr;

    // Flip-discard back buffers have undefined old contents. Always rebuild
    // the whole output from the persistent texture before one atomic flip.
    ID3D11Texture2D *back = NULL;
    hr = IDXGISwapChain2_GetBuffer(gpu.chain, 0, &IID_ID3D11Texture2D, (void **)&back);
    if (FAILED(hr)) return hr;
    if (width == area.right && height == area.bottom) {
        ID3D11DeviceContext_CopyResource(gpu.ctx, (ID3D11Resource *)back, (ID3D11Resource *)gpu.desktop);
    } else {
        hr = scale(back, dest);
    }
    RELEASE(back);
    if (FAILED(hr)) return hr;
    gpu.ready = 0;
    return IDXGISwapChain2_Present(gpu.chain, 1, 0);
}
